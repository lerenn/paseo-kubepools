package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parking"
)

var errParkingUnavailable = errors.New("parking authority unavailable")

type parkingClient struct {
	origin, directory string
}

type parkingQuery struct {
	Principal        string `json:"principal"`
	Sandbox          string `json:"sandbox"`
	OperationID      string `json:"operationId,omitempty"`
	ExpectedRevision string `json:"expectedRevision,omitempty"`
}

func configureParking(h *Handler, origin, directory string) (*Handler, error) {
	if origin == "" && directory == "" {
		return h, nil
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || origin != "https://"+u.Host ||
		strings.HasSuffix(u.Host, ":") || !filepath.IsAbs(directory) || h.leader == nil || h.allowDirect {
		return nil, errors.New("parking requires leadership, gateway-only access, an HTTPS origin and a dedicated TLS directory")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return nil, errParkingUnavailable
		}
	}
	b := &parkingClient{origin: origin, directory: directory}
	if _, err := b.credentials(); err != nil {
		return nil, errParkingUnavailable
	}
	return h.WithParkingBackend(b), nil
}

// Resolve a single projected revision per call so CA and client identity
// rotate together. Never fall back to system roots or Gateway credentials.
func (b *parkingClient) credentials() (*tls.Config, error) {
	dir, err := filepath.EvalSymlinks(filepath.Join(b.directory, "..data"))
	if err != nil {
		return nil, errParkingUnavailable
	}
	ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, errParkingUnavailable
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return nil, errParkingUnavailable
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, Certificates: []tls.Certificate{pair}}, nil
}

func (b *parkingClient) call(ctx context.Context, action string, q parkingQuery) (parking.Snapshot, error) {
	var zero parking.Snapshot
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tc, err := b.credentials()
	if err != nil {
		return zero, errParkingUnavailable
	}
	payload, err := json.Marshal(q)
	if err != nil || len(payload) > parking.MaxBody {
		return zero, errParkingUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.origin+"/v1/parking/"+action, bytes.NewReader(payload))
	if err != nil {
		return zero, errParkingUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	// One transport per operation. RoundTrip does not follow redirects.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	transport := http.Transport{Protocols: protocols, DisableCompression: true, DisableKeepAlives: true}
	transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		// A chain-valid server that never requests a client identity is not
		// the mutually authenticated endpoint. Refuse before sending HTTP.
		requested := false
		config := tc.Clone()
		config.GetClientCertificate = func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
			pair := &config.Certificates[0]
			if err := info.SupportsCertificate(pair); err != nil {
				return nil, errParkingUnavailable
			}
			requested = true
			return pair, nil
		}
		d := tls.Dialer{Config: config}
		conn, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, errParkingUnavailable
		}
		if !requested {
			conn.Close()
			return nil, errParkingUnavailable
		}
		return conn, nil
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return zero, errParkingUnavailable
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 1 || resp.ProtoMinor != 1 || len(resp.Header.Values("Content-Encoding")) != 0 {
		return zero, errParkingUnavailable
	}
	if action != "status" {
		if resp.StatusCode != http.StatusNoContent || len(resp.Header.Values("Content-Length")) != 0 || len(resp.TransferEncoding) != 0 {
			return zero, errParkingUnavailable
		}
		return zero, nil
	}
	if resp.StatusCode != http.StatusOK || len(resp.Header.Values("Content-Type")) != 1 || resp.Header.Get("Content-Type") != "application/json" {
		return zero, errParkingUnavailable
	}
	s, ok := parking.ParseSnapshot(resp.Body)
	if !ok || !s.Matches(q.Principal, q.Sandbox, q.OperationID) {
		return zero, errParkingUnavailable
	}
	return s, nil
}

func (b *parkingClient) Lookup(ctx context.Context, principal, sandbox, id string) (parking.Snapshot, error) {
	return b.call(ctx, "status", parkingQuery{Principal: principal, Sandbox: sandbox, OperationID: id})
}

func (b *parkingClient) Apply(ctx context.Context, principal, sandbox string, op parking.Operation) error {
	if op.Action != "park" && op.Action != "requeue" {
		return errParkingUnavailable
	}
	_, err := b.call(ctx, op.Action, parkingQuery{Principal: principal, Sandbox: sandbox, OperationID: op.ID, ExpectedRevision: op.ExpectedRevision})
	return err
}
