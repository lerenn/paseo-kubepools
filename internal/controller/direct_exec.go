package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/execstream"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
)

const (
	directExecToken = "PASEO_DIRECT_EXEC_TOKEN"
	directExecCert  = "PASEO_DIRECT_EXEC_CERT"
	directExecKey   = "PASEO_DIRECT_EXEC_KEY"
	directExecMount = "/run/paseo-exec"
	directExecBin   = directExecMount + "/sandbox-exec"
)

func configureDirectExec(manifest *podManifest, image string) error {
	pod, ok := manifest.object.(podspec.Pod)
	if !ok {
		return errors.New("direct exec requires a sandbox pod manifest")
	}
	if pod.Spec["hostNetwork"] == true {
		return errors.New("direct exec requires a sandbox pod network")
	}
	cert, key, token, err := directExecCredentials()
	if err != nil {
		return err
	}
	main := pod.Spec["containers"].([]podspec.Object)[0]
	env, _ := main["env"].([]podspec.Object)
	main["env"] = append(env,
		podspec.Object{"name": directExecToken, "value": token},
		podspec.Object{"name": directExecCert, "value": cert},
		podspec.Object{"name": directExecKey, "value": key},
	)
	const volume = "paseo-direct-exec"
	mounts, _ := main["volumeMounts"].([]podspec.Object)
	main["volumeMounts"] = append(mounts, podspec.Object{"name": volume, "mountPath": directExecMount, "readOnly": true})
	main["command"] = []string{directExecBin}
	volumes, _ := pod.Spec["volumes"].([]podspec.Object)
	pod.Spec["volumes"] = append(volumes, podspec.Object{"name": volume, "emptyDir": podspec.Object{}})
	security, _ := pod.Spec["securityContext"].(podspec.Object)
	if security == nil {
		security = podspec.Object{}
		pod.Spec["securityContext"] = security
	}
	gid, exists := security["fsGroup"]
	if !exists {
		gid = 1000
		security["fsGroup"] = gid
	}
	init, _ := pod.Spec["initContainers"].([]podspec.Object)
	pod.Spec["initContainers"] = append(init, podspec.Object{
		"name": volume, "image": image,
		"command": []string{"/paseo-sandbox-exec", "install", directExecBin},
		"securityContext": podspec.Object{
			"runAsNonRoot": true, "runAsUser": 1000, "runAsGroup": gid,
			"allowPrivilegeEscalation": false, "capabilities": podspec.Object{"drop": []string{"ALL"}},
			"seccompProfile": podspec.Object{"type": "RuntimeDefault"},
		},
		"volumeMounts": []podspec.Object{{"name": volume, "mountPath": directExecMount}},
	})
	manifest.object = pod
	return nil
}

func directExecCredentials() (cert, key, token string, err error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", "", err
	}
	now := time.Now()
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return "", "", "", err
	}
	template := &x509.Certificate{
		SerialNumber: serial, DNSNames: []string{execstream.DirectServerName},
		NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(2, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	rawCert, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		return "", "", "", err
	}
	rawKey, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return "", "", "", err
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rawCert})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rawKey})), hex.EncodeToString(secret[:]), nil
}

func (c *Controller) execOpener(pod *leadership.SandboxPod) (execstream.Opener, error) {
	var cert, token string
	for _, container := range pod.Spec.Containers {
		if container.Name == "main" {
			for _, entry := range container.Env {
				switch entry.Name {
				case directExecCert:
					cert = entry.Value
				case directExecToken:
					token = entry.Value
				}
			}
			break
		}
	}
	if cert == "" && token == "" {
		return c.opener, nil
	}
	block, _ := pem.Decode([]byte(cert))
	if block == nil || token == "" || net.ParseIP(pod.Status.PodIP) == nil {
		return nil, errors.New("sandbox is missing its direct exec identity")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	direct := execstream.DirectOpener(net.JoinHostPort(pod.Status.PodIP, "17853"), token, certificate, execstream.DirectServerName)
	return func(ctx context.Context, command execstream.PodCommand) (execstream.Socket, error) {
		if command.TTY {
			return c.opener(ctx, command)
		}
		return direct(ctx, command)
	}, nil
}
