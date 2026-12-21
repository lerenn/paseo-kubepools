package execstream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const (
	channelProtocol = "v5.channel.k8s.io"
	maxKubeStdin    = 64 << 10
)

type kubeSocket struct{ *websocket.Conn }

func (s kubeSocket) Read() (byte, []byte, error) {
	for {
		kind, message, err := s.ReadMessage()
		if err != nil {
			return 0, nil, err
		}
		if kind == websocket.BinaryMessage && len(message) > 0 {
			return message[0], message[1:], nil
		}
	}
}
func (s kubeSocket) Send(channel byte, data []byte) error {
	// Kubernetes' channel decoder can treat each WebSocket frame as a separate
	// channel message. Keep each stdin chunk in one frame with its own channel byte.
	for channel == 0 && len(data) > maxKubeStdin {
		if err := s.sendMessage(channel, data[:maxKubeStdin]); err != nil {
			return err
		}
		data = data[maxKubeStdin:]
	}
	return s.sendMessage(channel, data)
}

func (s kubeSocket) sendMessage(channel byte, data []byte) error {
	message := make([]byte, len(data)+1)
	message[0] = channel
	copy(message[1:], data)
	return s.WriteMessage(websocket.BinaryMessage, message)
}

func kubeDialer(roots *x509.CertPool) websocket.Dialer {
	return websocket.Dialer{
		Subprotocols:     []string{channelProtocol},
		HandshakeTimeout: 10 * time.Second,
		WriteBufferSize:  maxKubeStdin + 1, // Gorilla includes the channel byte in its write buffer.
		TLSClientConfig:  &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
	}
}

func InCluster(namespace string) (Opener, error) {
	const serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT_HTTPS")
	if port == "" {
		port = os.Getenv("KUBERNETES_SERVICE_PORT")
	}
	if port == "" {
		port = "443"
	}
	if host == "" || namespace == "" {
		return nil, errors.New("Kubernetes service host and namespace are required")
	}
	ca, err := os.ReadFile(filepath.Join(serviceAccount, "ca.crt"))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid Kubernetes CA")
	}
	dialer := kubeDialer(roots)
	base := "wss://" + net.JoinHostPort(host, port) + "/api/v1/namespaces/" + url.PathEscape(namespace) + "/pods/"
	return func(ctx context.Context, command PodCommand) (Socket, error) {
		token, err := os.ReadFile(filepath.Join(serviceAccount, "token"))
		if err != nil {
			return nil, err
		}
		container := command.Container
		if container == "" {
			container = "main"
		}
		query := url.Values{
			"container": {container}, "command": command.Args, "stdout": {"true"},
			"stdin": {strconv.FormatBool(command.Stdin)}, "tty": {strconv.FormatBool(command.TTY)},
			"stderr": {strconv.FormatBool(!command.TTY)},
		}
		socket, response, err := dialer.DialContext(ctx, base+url.PathEscape(command.Pod)+"/exec?"+query.Encode(),
			http.Header{"Authorization": {"Bearer " + strings.TrimSpace(string(token))}})
		if err != nil {
			if response != nil {
				_ = response.Body.Close()
			}
			return nil, err
		}
		if socket.Subprotocol() != channelProtocol {
			_ = socket.Close()
			return nil, errors.New("Kubernetes exec did not negotiate the required channel protocol")
		}
		socket.SetReadLimit(8 * maxFrame)
		return kubeSocket{socket}, nil
	}, nil
}
