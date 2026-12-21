package execstream

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
)

// serveLocalPipes runs an exec request inside the sandbox's main container. Its
// caller owns transport authentication and serializes writes to the stream.
func serveLocalPipes(ctx context.Context, socket Socket, request PodCommand) error {
	if request.TTY || len(request.Args) == 0 {
		return errors.New("invalid pipe exec request")
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	command := exec.CommandContext(ctx, request.Args[0], request.Args[1:]...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		return syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	}

	var outputLock sync.Mutex
	send := func(channel byte, data []byte) error {
		outputLock.Lock()
		defer outputLock.Unlock()
		err := socket.Send(channel, data)
		if err != nil {
			cancel()
		}
		return err
	}
	command.Stdout = localOutput{channel: 1, send: send}
	command.Stderr = localOutput{channel: 2, send: send}

	var stdin io.WriteCloser
	if request.Stdin {
		var err error
		stdin, err = command.StdinPipe()
		if err != nil {
			return err
		}
		defer stdin.Close()
	}

	if err := command.Start(); err != nil {
		return sendLocalStatus(send, err)
	}

	go func() {
		for {
			channel, payload, err := socket.Read()
			if err != nil {
				cancel()
				return
			}
			if stdin == nil {
				continue
			}
			switch channel {
			case 0:
				if _, err := stdin.Write(payload); err != nil {
					_ = stdin.Close()
				}
			case 255:
				_ = stdin.Close()
			}
		}
	}()

	return sendLocalStatus(send, command.Wait())
}

type localOutput struct {
	channel byte
	send    func(byte, []byte) error
}

func (output localOutput) Write(data []byte) (int, error) {
	if err := output.send(output.channel, data); err != nil {
		return 0, err
	}
	return len(data), nil
}

func sendLocalStatus(send func(byte, []byte) error, err error) error {
	status := map[string]any{"status": "Success"}
	if err != nil {
		status["status"] = "Failure"
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code := exit.ExitCode()
			if signal, ok := exit.Sys().(syscall.WaitStatus); ok && signal.Signaled() {
				code = 128 + int(signal.Signal())
			}
			status["details"] = map[string]any{"causes": []map[string]string{
				{"reason": "ExitCode", "message": strconv.Itoa(code)},
			}}
		} else {
			status["message"] = "Could not start sandbox process."
		}
	}
	payload, _ := json.Marshal(status)
	return send(3, payload)
}
