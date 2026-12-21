package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

type writerFence struct {
	endpoint string
	token    string
	client   http.Client
}

type writerIdentity struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
	Node      string `json:"node"`
}

func newWriterFence(endpoint, tokenFile, caFile string) (*writerFence, error) {
	if endpoint == "" && tokenFile == "" && caFile == "" {
		return nil, nil
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" || tokenFile == "" || caFile == "" {
		return nil, errors.New("writer fence requires an HTTPS endpoint, a token file and a CA file")
	}
	tokenData, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read writer fence token: %w", err)
	}
	token := strings.TrimSpace(string(tokenData))
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("invalid writer fence token")
	}
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read writer fence CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid writer fence CA")
	}
	return &writerFence{
		endpoint: endpoint,
		token:    token,
		client: http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (f *writerFence) eligible(pod *leadership.WorkspacePod) bool {
	return f != nil &&
		pod.Metadata.DeletionTimestamp != nil && pod.Spec.NodeName != "" &&
		(pod.Status.Phase == "Failed" || pod.Status.Phase == "Succeeded") &&
		slices.Contains(pod.Metadata.Finalizers, sessionstorage.Finalizer)
}

func (f *writerFence) stopped(ctx context.Context, pod *leadership.WorkspacePod) (bool, error) {
	identity := writerIdentity{
		Namespace: pod.Metadata.Namespace,
		Name:      pod.Metadata.Name,
		UID:       pod.Metadata.UID,
		Node:      pod.Spec.NodeName,
	}
	body, err := json.Marshal(identity)
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.endpoint, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("verify session writer on its host: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return true, nil
	case http.StatusConflict:
		return false, nil
	default:
		return false, fmt.Errorf("writer fence returned HTTP %d", resp.StatusCode)
	}
}
