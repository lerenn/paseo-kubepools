package execstream

import (
	"context"
	"crypto/subtle"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/gorilla/websocket"
)

const directExecPath = "/exec"

const DirectServerName = "sandbox-exec.paseo.internal"

// DirectHandler requires a pod-specific token over TLS. Serve it from the main
// container so the command inherits that container's filesystem and identity.
func DirectHandler(token string) http.Handler {
	upgrader := websocket.Upgrader{
		Subprotocols:    []string{channelProtocol},
		WriteBufferSize: maxKubeStdin + 1,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != directExecPath {
			http.NotFound(w, r)
			return
		}
		if r.TLS == nil || token == "" || subtle.ConstantTimeCompare(
			[]byte(r.Header.Get("Authorization")), []byte("Bearer "+token),
		) != 1 {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetReadLimit(maxStart)
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		kind, data, err := conn.ReadMessage()
		if err != nil || kind != websocket.BinaryMessage {
			return
		}
		var request PodCommand
		if err := json.Unmarshal(data, &request); err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Time{})
		conn.SetReadLimit(maxKubeStdin + 1)
		stop := context.AfterFunc(r.Context(), func() { _ = conn.Close() })
		defer stop()
		_ = serveLocalPipes(r.Context(), kubeSocket{conn}, request)
	})
}

// DirectOpener dials a specific pod's exec endpoint using its certificate as
// the only trust root. The host must be covered by that certificate.
func DirectOpener(host, token string, certificate *x509.Certificate, serverName string) Opener {
	roots := x509.NewCertPool()
	roots.AddCert(certificate)
	dialer := kubeDialer(roots)
	dialer.TLSClientConfig.ServerName = serverName
	endpoint := url.URL{Scheme: "wss", Host: host, Path: directExecPath}
	return func(ctx context.Context, command PodCommand) (Socket, error) {
		conn, response, err := dialer.DialContext(ctx, endpoint.String(),
			http.Header{"Authorization": {"Bearer " + token}})
		if err != nil {
			if response != nil {
				_ = response.Body.Close()
			}
			return nil, err
		}
		if conn.Subprotocol() != channelProtocol {
			_ = conn.Close()
			return nil, errors.New("sandbox exec did not negotiate the required channel protocol")
		}
		data, err := json.Marshal(command)
		if err == nil && len(data) > maxStart {
			err = errors.New("sandbox command too large")
		}
		if err == nil {
			err = conn.WriteMessage(websocket.BinaryMessage, data)
		}
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		conn.SetReadLimit(8 * maxFrame)
		return kubeSocket{conn}, nil
	}
}
