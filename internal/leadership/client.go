package leadership

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Owner struct {
	APIVersion string `json:"apiVersion,omitempty"`
	UID        string `json:"uid"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Controller bool   `json:"controller,omitempty"`
}

type Metadata struct {
	Namespace         string            `json:"namespace,omitempty"`
	Name              string            `json:"name"`
	UID               string            `json:"uid,omitempty"`
	ResourceVersion   string            `json:"resourceVersion,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Owners            []Owner           `json:"ownerReferences,omitempty"`
	CreationTimestamp *time.Time        `json:"creationTimestamp,omitempty"`
	DeletionTimestamp *time.Time        `json:"deletionTimestamp,omitempty"`
}

type Pod struct {
	Metadata Metadata `json:"metadata"`
	Status   struct {
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
		ContainerStatuses []struct {
			RestartCount int `json:"restartCount"`
			State        struct {
				Running *json.RawMessage `json:"running"`
			} `json:"state"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

type ReplicaSet struct {
	Metadata Metadata `json:"metadata"`
}

type Lease struct {
	APIVersion string   `json:"apiVersion"`
	Kind       string   `json:"kind"`
	Metadata   Metadata `json:"metadata"`
	Spec       struct {
		Holder          string `json:"holderIdentity"`
		DurationSeconds int    `json:"leaseDurationSeconds,omitempty"`
		Acquired        string `json:"acquireTime,omitempty"`
		Renewed         string `json:"renewTime,omitempty"`
		Transitions     int    `json:"leaseTransitions,omitempty"`
	} `json:"spec"`
}

type Client interface {
	Lease(context.Context, string) (*Lease, error)
	WriteLease(context.Context, *Lease, bool) (*Lease, error)
	Pod(context.Context, string) (*Pod, error)
	ReplicaSet(context.Context, string) (*ReplicaSet, error)
}

type KubeClient struct {
	origin, namespace, tokenFile string
	http                         *http.Client
}

func InCluster(namespace string) (*KubeClient, error) {
	const serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT_HTTPS")
	if port == "" {
		port = os.Getenv("KUBERNETES_SERVICE_PORT")
	}
	if port == "" {
		port = "443"
	}
	if host == "" || port == "" || namespace == "" {
		return nil, fmt.Errorf("Kubernetes service host, port and Pod namespace are required")
	}
	ca, err := os.ReadFile(filepath.Join(serviceAccount, "ca.crt"))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("invalid Kubernetes CA")
	}
	return &KubeClient{
		origin: "https://" + net.JoinHostPort(host, port), namespace: namespace,
		tokenFile: filepath.Join(serviceAccount, "token"),
		http: &http.Client{Timeout: 15 * time.Second,
			Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

var ErrConflict = fmt.Errorf("Kubernetes resource version conflict")

func (k *KubeClient) Lease(ctx context.Context, name string) (*Lease, error) {
	var lease Lease
	found, err := k.request(ctx, http.MethodGet, k.path("/apis/coordination.k8s.io/v1", "leases", name), nil, &lease)
	if !found || err != nil {
		return nil, err
	}
	return &lease, nil
}

func (k *KubeClient) WriteLease(ctx context.Context, lease *Lease, create bool) (*Lease, error) {
	method, name := http.MethodPut, lease.Metadata.Name
	if create {
		method, name = http.MethodPost, ""
	}
	var written Lease
	found, err := k.request(ctx, method, k.path("/apis/coordination.k8s.io/v1", "leases", name), lease, &written)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrConflict
	}
	return &written, nil
}

func (k *KubeClient) Pod(ctx context.Context, name string) (*Pod, error) {
	var pod Pod
	found, err := k.request(ctx, http.MethodGet, k.path("/api/v1", "pods", name), nil, &pod)
	if !found || err != nil {
		return nil, err
	}
	return &pod, nil
}

func (k *KubeClient) ReplicaSet(ctx context.Context, name string) (*ReplicaSet, error) {
	var set ReplicaSet
	found, err := k.request(ctx, http.MethodGet, k.path("/apis/apps/v1", "replicasets", name), nil, &set)
	if !found || err != nil {
		return nil, err
	}
	return &set, nil
}

func (k *KubeClient) path(api, resource, name string) string {
	path := api + "/namespaces/" + url.PathEscape(k.namespace) + "/" + resource
	if name != "" {
		path += "/" + url.PathEscape(name)
	}
	return path
}

const maxAPIResponseBytes = 4 << 20

var errAPIResponseTooLarge = errors.New("Kubernetes API response exceeds size limit")

func (k *KubeClient) request(ctx context.Context, method, path string, input, result any) (bool, error) {
	return k.requestWithType(ctx, method, path, input, result, "application/json")
}

func (k *KubeClient) requestWithType(ctx context.Context, method, path string, input, result any, contentType string) (bool, error) {
	token, err := os.ReadFile(k.tokenFile)
	if err != nil {
		return false, err
	}
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return false, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.origin+path, body)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return false, nil
	case resp.StatusCode == http.StatusConflict:
		return false, ErrConflict
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		failure := &APIError{Method: method, Status: resp.StatusCode}
		if resp.StatusCode == http.StatusForbidden {
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 16_385))
			if len(data) <= 16_384 {
				failure.AuthorizationDenied = isPodAuthorizationDenial(data)
			}
		}
		return false, failure
	default:
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
		if err != nil {
			return false, err
		}
		if len(data) > maxAPIResponseBytes {
			return false, fmt.Errorf("%w (%d bytes)", errAPIResponseTooLarge, maxAPIResponseBytes)
		}
		if err := json.Unmarshal(data, result); err != nil {
			return false, err
		}
		return true, nil
	}
}
