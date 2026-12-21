package execstream

import (
	"context"
	"fmt"
	"io"
)

// Exchange streams opaque bytes on a previously verified worker socket.
// Closing input interrupts a client that is still writing after remote exit.
func Exchange(ctx context.Context, socket Socket, input io.ReadCloser, output io.Writer, duplex bool) error {
	sent := make(chan error, 1)
	go func() {
		_, err := io.Copy(stdinWriter{socket}, input)
		if err == nil {
			err = socket.Send(255, []byte{0})
		}
		sent <- err
		if err != nil {
			_ = socket.Close()
		}
	}()
	stop := context.AfterFunc(ctx, func() { _ = socket.Close() })
	defer stop()

	status, readErr := readStatus(socket, output)
	_ = input.Close()
	if readErr != nil || status.code != 0 {
		_ = socket.Close()
	}
	sendErr := <-sent
	if err := ctx.Err(); err != nil {
		return err
	}
	if readErr == nil && status.code != 0 {
		return fmt.Errorf("Kubernetes exec exited with code %d: %s", status.code, status.message)
	}
	if sendErr != nil && !duplex {
		return fmt.Errorf("send Kubernetes exec input: %w", sendErr)
	}
	return readErr
}

func readStatus(socket Socket, output io.Writer) (response, error) {
	for {
		channel, payload, err := socket.Read()
		if err != nil {
			return response{}, fmt.Errorf("read Kubernetes exec status: %w", err)
		}
		switch channel {
		case 1:
			if _, err := output.Write(payload); err != nil {
				return response{}, err
			}
		case 3:
			return parseStatus(payload), nil
		}
	}
}

type stdinWriter struct{ Socket }

func (w stdinWriter) Write(data []byte) (int, error) {
	if err := w.Send(0, data); err != nil {
		return 0, err
	}
	return len(data), nil
}
