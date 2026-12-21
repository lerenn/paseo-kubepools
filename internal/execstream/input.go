package execstream

import (
	"context"
	"fmt"
	"io"
)

// SendInput streams input to a trusted command and waits for Kubernetes to
// report a successful exit. It owns input and closes it on cancellation or
// early remote exit to unblock an in-flight read.
func SendInput(ctx context.Context, open Opener, command PodCommand, input io.ReadCloser) error {
	return Exchange(ctx, open, command, input, io.Discard)
}

// Exchange connects stdin and stdout to a trusted command without a TTY.
func Exchange(ctx context.Context, open Opener, command PodCommand, input io.ReadCloser, output io.Writer) error {
	command.Stdin = true
	command.TTY = false
	socket, err := open(ctx, command)
	if err != nil {
		_ = input.Close()
		return err
	}
	defer socket.Close()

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
	if sendErr != nil {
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
