package execstream

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

type testSocket struct {
	output chan testFrame
	input  chan testFrame
}

type testFrame struct {
	kind    byte
	payload string
}

func (s *testSocket) Read() (byte, []byte, error) {
	out, ok := <-s.output
	if !ok {
		return 0, nil, io.EOF
	}
	return out.kind, []byte(out.payload), nil
}
func (s *testSocket) Send(kind byte, payload []byte) error {
	s.input <- testFrame{kind, string(payload)}
	return nil
}
func (*testSocket) Close() error { return nil }

func TestExecMatchesFrameContract(t *testing.T) {
	socket := &testSocket{output: make(chan testFrame), input: make(chan testFrame, 4)}
	var command PodCommand
	var exit ExitClass
	options := Options{
		Pod: "workspace-test", Root: "/work/project",
		OnExit:          func(result ExitClass) { exit = result },
		KeepEnvironment: []string{"GIT_CONFIG_COUNT"},
		Open: func(_ context.Context, call PodCommand) (Socket, error) {
			if !call.Stdin {
				closed := make(chan testFrame)
				close(closed)
				return &testSocket{output: closed}, nil
			}
			command = call
			return socket, nil
		},
	}
	var input bytes.Buffer
	_ = writeFrame(&input, 0, []byte(`{"command":["cat"],"cwd":"/work/project","env":{"GIT_CONFIG_COUNT":"0","OK":"yes"}}`))
	_ = writeFrame(&input, 1, []byte("hello\n"))
	_ = writeFrame(&input, 3, nil)
	var stdin, eof testFrame
	inputDone := make(chan struct{})
	go func() {
		stdin, eof = <-socket.input, <-socket.input
		socket.output <- testFrame{1, "hello\n"}
		socket.output <- testFrame{3, `{"status":"Success"}`}
		close(socket.output)
		close(inputDone)
	}()
	request := httptest.NewRequest(http.MethodPost, "/v1/sandboxes/test/exec", &input)
	recorder := httptest.NewRecorder()
	if err := options.Serve(recorder, request); err != nil {
		t.Fatal(err)
	}
	<-inputDone
	if exit != ExitComplete {
		t.Fatalf("exit class = %q", exit)
	}
	if stdin != (testFrame{0, "hello\n"}) || eof != (testFrame{255, "\x00"}) {
		t.Fatalf("unexpected Kubernetes input %+v, %+v", stdin, eof)
	}
	if recorder.Code != http.StatusOK || !slices.Contains(command.Args, "OK=yes") ||
		slices.Contains(command.Args, "GIT_CONFIG_COUNT=0") {
		t.Fatalf("invalid exec command or status: %v, %d", command, recorder.Code)
	}
	for _, expected := range []testFrame{{1, "hello\n"}, {3, "\x00"}} {
		kind, payload, err := frame(recorder.Body)
		if err != nil || (testFrame{kind, string(payload)}) != expected {
			t.Fatalf("received %d %q %v, expected %+v", kind, payload, err, expected)
		}
	}
}

func TestStartRejectsNullAndEscapingPaths(t *testing.T) {
	for _, value := range []string{
		`{"command":["sh",null],"cwd":"/work/project"}`,
		`{"command":["sh"],"cwd":"/work/project","tty":null}`,
		`{"command":["sh"],"cwd":"/work/project","env":{"A":null}}`,
		`{"command":["sh"],"cwd":"/work/project/.."}`,
		`{"command":["sh"],"cwd":"/work/project-other"}`,
	} {
		if _, err := parseStart([]byte(value), "/work/project"); err == nil {
			t.Errorf("accepted %s", value)
		}
	}
	if _, err := parseStart([]byte(strings.Repeat("x", maxStart+1)), "/work/project"); err == nil {
		t.Fatal("accepted oversized START frame")
	}
}

func TestExecLifecycleExitClasses(t *testing.T) {
	for _, test := range []struct {
		name, status string
		cancel       bool
		want         ExitClass
	}{
		{name: "nonzero", status: `{"status":"Failure","details":{"causes":[{"reason":"ExitCode","message":"17"}]}}`, want: ExitNonzero},
		{name: "protocol", status: `{"status":"Failure","message":"secret diagnostic"}`, want: ExitProtocol},
		{name: "socket early EOF", want: ExitTransport},
		{name: "client disconnected", cancel: true, want: ExitDisconnected},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			socket := &testSocket{output: make(chan testFrame, 1), input: make(chan testFrame, 1)}
			if test.status != "" {
				socket.output <- testFrame{3, test.status}
			}
			close(socket.output)
			var got ExitClass
			options := Options{
				Root:   "/work/project",
				OnExit: func(exit ExitClass) { got = exit },
				Open: func(_ context.Context, command PodCommand) (Socket, error) {
					if command.Stdin && test.cancel {
						cancel()
					}
					return socket, nil
				},
			}
			var input bytes.Buffer
			_ = writeFrame(&input, 0, []byte(`{"command":["cat"],"cwd":"/work/project","env":{}}`))
			request := httptest.NewRequest(http.MethodPost, "/v1/sandboxes/test/exec", &input).WithContext(ctx)
			if err := options.Serve(httptest.NewRecorder(), request); err != nil || got != test.want {
				t.Fatalf("lifecycle outcome = %q and error = %v, want %q", got, err, test.want)
			}
		})
	}
}
