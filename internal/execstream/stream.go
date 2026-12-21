// Package execstream bridges Paseo HTTP/2 exec frames to Kubernetes channel WebSockets.
package execstream

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

const (
	maxFrame     = 1 << 20
	maxStart     = 64 << 10
	stateDir     = "/tmp/sbx"
	startScript  = `mkdir -p "$1" && echo $$ >"$2" || exit 126; d=$3; shift 3; cd "$d" || exit 126; exec env -- "$@"`
	signalScript = `p=$(cat "$1" 2>/dev/null) || exit 0; [ -n "$p" ] || exit 0; kill -s "$2" "-$p" 2>/dev/null || kill -s "$2" "$p" 2>/dev/null; [ "$2" = KILL ] && rm -f "$1"; exit 0`
	cleanScript  = `rm -f "$1"`
)

type Socket interface {
	Read() (byte, []byte, error)
	Send(byte, []byte) error
	Close() error
}

type PodCommand struct {
	Container  string
	Pod        string
	Args       []string
	TTY, Stdin bool
}

type Opener func(context.Context, PodCommand) (Socket, error)

type Options struct {
	Open                 Opener
	Pod, Root, Workspace string
	Mappings             []sessionstorage.Mapping
	KeepEnvironment      []string
	OnExit               func(ExitClass)
}

type start struct {
	Command []string          `json:"command"`
	Cwd     string            `json:"cwd"`
	Env     map[string]string `json:"env"`
	TTY     bool              `json:"tty"`
	Size
}

type Size struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

func (s Size) valid() bool {
	return s.Cols >= 1 && s.Cols <= 1000 && s.Rows >= 1 && s.Rows <= 1000
}

func (s Size) payload() []byte {
	out, _ := json.Marshal(struct{ Width, Height int }{Width: s.Cols, Height: s.Rows})
	return out
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func text(value string, length int) bool {
	return !strings.ContainsRune(value, 0) && len(utf16.Encode([]rune(value))) <= length
}

func parseStart(payload []byte, root string) (start, error) {
	if len(payload) > maxStart {
		return start{}, errors.New("Start frame too large.")
	}
	// Go accepts JSON null for non-pointer primitive fields. Reject it in the
	// same places the Node wire protocol requires explicit strings and booleans.
	var raw struct {
		Command []*string
		Env     map[string]*string
		TTY     json.RawMessage
	}
	err := json.Unmarshal(payload, &raw)
	if err != nil || slices.Contains(raw.Command, nil) || string(raw.TTY) == "null" {
		return start{}, errors.New("Invalid workspace command, environment or working directory.")
	}
	for _, entry := range raw.Env {
		if entry == nil {
			return start{}, errors.New("Invalid workspace command, environment or working directory.")
		}
	}
	value := start{Env: make(map[string]string)}
	err = json.Unmarshal(payload, &value)
	clean := path.Clean(value.Cwd)
	if err != nil || len(value.Command) < 1 || len(value.Command) > 1024 ||
		value.Command[0] == "" || strings.Contains(value.Command[0], "=") ||
		!text(value.Cwd, 4096) || (clean != value.Cwd && clean+"/" != value.Cwd) ||
		(value.Cwd != root && !strings.HasPrefix(value.Cwd, root+"/")) ||
		value.Env == nil || len(value.Env) > 512 || (value.TTY && !value.Size.valid()) {
		return start{}, errors.New("Invalid workspace command, environment or working directory.")
	}
	for _, arg := range value.Command {
		if !text(arg, 32768) {
			return start{}, errors.New("Invalid workspace command, environment or working directory.")
		}
	}
	for name, value := range value.Env {
		if !envName.MatchString(name) || !text(value, 32768) {
			return start{}, errors.New("Invalid workspace command, environment or working directory.")
		}
	}
	return value, nil
}

func frame(input io.Reader) (byte, []byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(input, header[:]); err != nil {
		return 0, nil, err
	}
	length := binary.BigEndian.Uint32(header[1:])
	if length > maxFrame {
		return 0, nil, errors.New("frame too large")
	}
	payload := make([]byte, int(length))
	_, err := io.ReadFull(input, payload)
	return header[0], payload, err
}

func writeFrame(out io.Writer, kind byte, payload []byte) error {
	var header [5]byte
	header[0] = kind
	binary.BigEndian.PutUint32(header[1:], uint32(len(payload)))
	if _, err := out.Write(header[:]); err != nil {
		return err
	}
	_, err := out.Write(payload)
	return err
}

type ExitClass string

const (
	ExitComplete     ExitClass = "complete"
	ExitNonzero      ExitClass = "nonzero"
	ExitDisconnected ExitClass = "disconnected"
	ExitTransport    ExitClass = "transport"
	ExitProtocol     ExitClass = "protocol"
	ExitRejected     ExitClass = "rejected"
)

type response struct {
	code    byte
	message string
	exit    ExitClass
}

func parseStatus(payload []byte) response {
	var status struct {
		Status  string
		Message string
		Details struct {
			Causes []struct{ Reason, Message string }
		}
	}
	if err := json.Unmarshal(payload, &status); err != nil {
		return response{125, "Unreadable exec status.", ExitProtocol}
	}
	if status.Status == "Success" {
		return response{exit: ExitComplete}
	}
	for _, cause := range status.Details.Causes {
		if cause.Reason == "ExitCode" {
			code, err := strconv.Atoi(cause.Message)
			if err != nil || code <= 0 {
				code = 1
			}
			return response{code: byte(min(255, code)), exit: ExitNonzero}
		}
	}
	if status.Message == "" {
		status.Message = "Workspace exec failed."
	}
	return response{125, status.Message, ExitProtocol}
}

type Rejection struct {
	Status  int
	Message string
}

func (r *Rejection) Error() string { return r.Message }

func (o Options) helper(args []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	socket, err := o.Open(ctx, PodCommand{Pod: o.Pod, Args: args})
	if err != nil {
		return
	}
	defer socket.Close()
	stop := context.AfterFunc(ctx, func() { _ = socket.Close() })
	defer stop()
	for {
		channel, _, err := socket.Read()
		if err != nil || channel == 3 {
			return
		}
	}
}

func (o Options) terminate(pidFile string) {
	go o.helper([]string{"sh", "-c", signalScript, "sbx", pidFile, "TERM"})
	time.AfterFunc(3*time.Second, func() {
		o.helper([]string{"sh", "-c", signalScript, "sbx", pidFile, "KILL"})
	})
}

var signals = []string{"TERM", "INT", "HUP", "QUIT", "KILL", "WINCH"}

func (o Options) input(body io.Reader, socket Socket, pidFile string) error {
	closed := false
	for {
		kind, payload, err := frame(body)
		if errors.Is(err, io.EOF) {
			if closed {
				return nil
			}
			return socket.Send(255, []byte{0})
		}
		if err != nil {
			return fmt.Errorf("malformed frame: %w", err)
		}
		switch kind {
		case 1:
			if !closed {
				err = socket.Send(0, payload)
			}
		case 2:
			var size Size
			if json.Unmarshal(payload, &size) == nil && size.valid() {
				err = socket.Send(4, size.payload())
			}
		case 3:
			if !closed {
				closed = true
				err = socket.Send(255, []byte{0})
			}
		case 4:
			var signal struct{ Signal string }
			if json.Unmarshal(payload, &signal) == nil && slices.Contains(signals, signal.Signal) {
				o.helper([]string{"sh", "-c", signalScript, "sbx", pidFile, signal.Signal})
			}
		}
		if err != nil {
			return err
		}
	}
}

func (o Options) Serve(w http.ResponseWriter, r *http.Request) error {
	exit := ExitRejected
	defer func() {
		if o.OnExit != nil {
			if exit != ExitComplete && exit != ExitNonzero && r.Context().Err() != nil {
				exit = ExitDisconnected
			}
			o.OnExit(exit)
		}
	}()
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(10 * time.Second))
	kind, payload, err := frame(r.Body)
	_ = controller.SetReadDeadline(time.Time{})
	if err != nil {
		var timeout net.Error
		switch {
		case errors.As(err, &timeout) && timeout.Timeout():
			return &Rejection{408, "Timed out waiting for the start frame."}
		case errors.Is(err, io.EOF):
			return &Rejection{400, "Missing start frame."}
		default:
			return &Rejection{400, "Malformed frame."}
		}
	}
	if kind != 0 {
		return &Rejection{400, "The first frame must be START."}
	}
	spec, err := parseStart(payload, o.Root)
	if err != nil {
		return &Rejection{400, err.Error()}
	}
	for _, key := range o.KeepEnvironment {
		delete(spec.Env, key)
	}
	if o.Mappings != nil {
		spec.Command, err = sessionstorage.Command(o.Mappings, o.Workspace, spec.Command)
		if err != nil {
			return err
		}
	}
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return err
	}
	pidFile := stateDir + "/pid." + hex.EncodeToString(random)
	args := []string{"sh", "-c", startScript, "sbx", stateDir, pidFile, spec.Cwd}
	for name, value := range spec.Env {
		args = append(args, name+"="+value)
	}
	args = append(args, spec.Command...)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if err := controller.Flush(); err != nil {
		exit = ExitDisconnected
		return nil
	}
	finish := func(result response) {
		exit = result.exit
		if result.message != "" {
			if err := writeFrame(w, 2, []byte(result.message+"\n")); err != nil {
				exit = ExitDisconnected
				return
			}
		}
		if err := writeFrame(w, 3, []byte{result.code}); err != nil {
			exit = ExitDisconnected
		}
	}
	socket, err := o.Open(r.Context(), PodCommand{Pod: o.Pod, Args: args, TTY: spec.TTY, Stdin: true})
	if err != nil {
		finish(response{255, "Lost the connection to the workspace.", ExitTransport})
		return nil
	}
	defer socket.Close()
	stop := context.AfterFunc(r.Context(), func() { _ = socket.Close() })
	defer stop()
	if spec.TTY {
		if err := socket.Send(4, spec.Size.payload()); err != nil {
			o.terminate(pidFile)
			finish(response{255, "Lost the connection to the workspace.", ExitTransport})
			return nil
		}
	}
	inputErrors := make(chan error, 1)
	go func() {
		if err := o.input(r.Body, socket, pidFile); err != nil {
			inputErrors <- err
			_ = socket.Close()
		}
	}()
	defer r.Body.Close()
	var result *response
loop:
	for {
		channel, data, err := socket.Read()
		if err != nil {
			break
		}
		switch channel {
		case 1, 2:
			for len(data) > 0 {
				size := min(len(data), maxFrame)
				if err := writeFrame(w, channel, data[:size]); err != nil {
					exit = ExitDisconnected
					break loop
				}
				data = data[size:]
			}
			if err := controller.Flush(); err != nil {
				exit = ExitDisconnected
				break loop
			}
		case 3:
			value := parseStatus(data)
			result = &value
		}
	}
	if result != nil {
		go o.helper([]string{"sh", "-c", cleanScript, "sbx", pidFile})
		finish(*result)
		return nil
	}
	o.terminate(pidFile)
	if exit == ExitDisconnected || r.Context().Err() != nil {
		return nil
	}
	select {
	case err := <-inputErrors:
		if strings.HasPrefix(err.Error(), "malformed frame:") {
			finish(response{125, "Malformed frame.", ExitProtocol})
			return nil
		}
	default:
	}
	finish(response{255, "Lost the connection to the workspace.", ExitTransport})
	return nil
}
