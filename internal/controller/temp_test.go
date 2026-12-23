package controller

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/execstream"
	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/parking"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

const sampleAPI = `{
 "port":9443,"audience":"tasks","serviceAccount":"member","path":"/v1/tasks","stream":"attach",
 "sizeHeader":"X-Input-Size","maxSize":9000000000,"maxBodyBytes":16384,
 "pools":{"tools":{"namePrefix":"task-","ownerLabel":"example.org/parent",
 "ttlSecondsAfterFinished":120,
 "container":{"name":"renderer","image":"example.org/tool@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
 "command":["/render"],"args":["wait","${id}"],"securityContext":{"privileged":false,"allowPrivilegeEscalation":false}},
 "volumes":[{"name":"buffer","emptyDir":{}}],
 "inputCommand":["/render","read","${id}","${size}"],"streamCommand":["/render","attach"]}}
}`

const objectID = "0123456789abcdef01234567"

type jobFixture struct {
	inventories int
	*parkingAPI
	t                                                        *testing.T
	cfg                                                      workloadConfig
	parent                                                   leadership.PodIdentity
	job                                                      *leadership.TemporaryJob
	worker                                                   *leadership.WorkspacePod
	creates, removes                                         int
	ambiguous, failDelete, failList, badToken, pendingWorker bool
	listed                                                   chan struct{}
	listOnce                                                 sync.Once
}

func (j *jobFixture) ReviewPodToken(_ context.Context, token, audience, account string) (leadership.PodIdentity, error) {
	if j.badToken || token != "example" || audience != "tasks" || account != "member" {
		return leadership.PodIdentity{}, nil
	}
	return j.parent, nil
}
func (j *jobFixture) GetTemporaryJob(_ context.Context, name string) (*leadership.TemporaryJob, error) {
	if j.job != nil && name == j.job.Metadata.Name {
		return j.job, nil
	}
	return nil, nil
}
func (j *jobFixture) CreateTemporaryJob(_ context.Context, raw any) (*leadership.TemporaryJob, error) {
	if j.job != nil {
		return nil, leadership.ErrConflict
	}
	j.creates++
	b := wireJSON(raw)
	var job leadership.TemporaryJob
	var spec struct {
		Spec struct {
			BackoffLimit *int
			Template     struct {
				Metadata leadership.Metadata
				Spec     struct {
					RestartPolicy                                    string
					AutomountServiceAccountToken, EnableServiceLinks *bool
					Containers                                       []struct {
						Name string
						Args []string
					}
				}
			}
		}
	}
	if json.Unmarshal(b, &job) != nil || json.Unmarshal(b, &spec) != nil {
		j.t.Fatal("invalid job")
	}
	s := spec.Spec.Template.Spec
	if spec.Spec.BackoffLimit == nil || *spec.Spec.BackoffLimit != 0 || s.AutomountServiceAccountToken == nil || *s.AutomountServiceAccountToken || s.EnableServiceLinks == nil || *s.EnableServiceLinks || s.RestartPolicy != "Never" || len(s.Containers) != 1 || !slices.Equal(s.Containers[0].Args, []string{"wait", objectID}) || spec.Spec.Template.Metadata.Labels["example.org/parent"] != j.parent.UID {
		j.t.Fatal("unexpected template")
	}
	job.Metadata.UID = fmt.Sprintf("job-%d", j.creates)
	j.job = &job
	if j.ambiguous {
		return nil, errors.New("response lost")
	}
	if !j.pendingWorker {
		w := new(leadership.WorkspacePod)
		w.Metadata.Name = "worker"
		w.Metadata.UID = "worker-instance"
		w.Metadata.Labels = spec.Spec.Template.Metadata.Labels
		w.Metadata.Labels["batch.kubernetes.io/controller-uid"] = job.Metadata.UID
		w.Metadata.Owners = []leadership.Owner{{APIVersion: "batch/v1", Kind: "Job", Name: job.Metadata.Name, UID: job.Metadata.UID, Controller: true}}
		w.Status.Phase = "Running"
		j.worker = w
	}
	return j.job, nil
}
func (j *jobFixture) ListWorkspacePods(_ context.Context, selector string) ([]leadership.WorkspacePod, error) {
	if strings.HasPrefix(selector, "batch.kubernetes.io/controller-uid=") {
		j.listOnce.Do(func() { close(j.listed) })
	}
	if selector == "" {
		j.inventories++
	}
	if j.failList {
		return nil, errors.New("incomplete inventory")
	}
	if j.worker != nil {
		return []leadership.WorkspacePod{*j.worker}, nil
	}
	return nil, nil
}
func (j *jobFixture) DeleteTemporaryJob(_ context.Context, job *leadership.TemporaryJob) error {
	if j.job == nil || job.Metadata.UID != j.job.Metadata.UID || job.Metadata.Owners[0].UID != j.parent.UID {
		j.t.Fatal("wrong owner")
	}
	if j.failDelete {
		return errors.New("delete failed")
	}
	j.removes++
	j.job = nil
	return nil
}

type testPipe struct {
	replies chan []byte
	closed  chan struct{}
	once    sync.Once
}

func newPipe() *testPipe {
	return &testPipe{replies: make(chan []byte, 8), closed: make(chan struct{})}
}
func (p *testPipe) Read() (byte, []byte, error) {
	select {
	case <-p.closed:
		return 0, nil, io.EOF
	case b := <-p.replies:
		if b == nil {
			return 3, []byte(`{"status":"Success"}`), nil
		}
		return 1, b, nil
	}
}
func (p *testPipe) Close() error { p.once.Do(func() { close(p.closed) }); return nil }
func (p *testPipe) Send(ch byte, b []byte) error {
	if ch == 255 {
		p.replies <- nil
	} else {
		p.replies <- bytes.Clone(b)
	}
	return nil
}

func newJobs(t *testing.T) (*manualFixture, *jobFixture, *workloadAPI) {
	t.Helper()
	f := newManual(t, parkingPool)
	if _, err := f.c.Launch(t.Context(), f.call); err != nil {
		t.Fatal(err)
	}
	j := &jobFixture{parkingAPI: f.api, t: t, parent: leadership.PodIdentity{Name: f.name, UID: f.api.pod.Metadata.UID}, listed: make(chan struct{})}
	if json.Unmarshal([]byte(sampleAPI), &j.cfg) != nil || j.cfg.validate(f.c.pools) != nil {
		t.Fatal("valid template rejected")
	}
	f.c.client = j
	f.c.jobs = j
	f.c.opener = func(_ context.Context, cmd execstream.PodCommand) (execstream.Socket, error) {
		if cmd.Container != "renderer" || cmd.Pod != "worker" || !cmd.Stdin || cmd.TTY || !slices.Equal(cmd.Args, []string{"/render", "read", objectID, "4096"}) {
			return nil, errors.New("wrong command")
		}
		return newPipe(), nil
	}
	return f, j, &workloadAPI{f.c, &j.cfg}
}

func workRequest(method string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, "/v1/tasks/"+objectID, body)
	req.Header.Set("Authorization", "Bearer example")
	req.Header.Set("X-Input-Size", "4096")
	return req
}
func sendWork(api *workloadAPI, method string) int {
	w := httptest.NewRecorder()
	api.ServeHTTP(w, workRequest(method, strings.NewReader("bytes")))
	return w.Code
}

func TestTemporaryWorkloadCycle(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprint("pending-", pending), func(t *testing.T) {
			f, j, a := newJobs(t)
			j.pendingWorker = pending
			end := make(chan int, 1)
			if pending {
				go func() { end <- sendWork(a, "PUT") }()
				select {
				case <-j.listed:
				case <-time.After(5 * time.Second):
					t.Fatal("never pending")
				}
			} else {
				if sendWork(a, "PUT") != 201 || sendWork(a, "GET") != 200 || sendWork(a, "PUT") != 409 {
					t.Fatal("launch contract")
				}
			}
			before := f.api.pod
			s := f.status(t, "")
			if !s.CanPark || f.apply(t, "park", "pause", s).State != "parking" {
				t.Fatal("no park")
			}
			if pending && <-end == 201 {
				t.Fatal("transfer succeeded after cancellation")
			}
			if j.removes != 1 || j.job != nil || j.creates != 1 || f.api.deletes != 1 || sendWork(a, "PUT") == 201 {
				t.Fatal("wrong workload disposition")
			}
			stoppedContainers(t, before)
			check := func(released bool) {
				t.Helper()
				calls := j.inventories
				err := f.c.writers.retireCandidate(t.Context(), before)
				if err != nil || j.inventories != calls+1 {
					t.Fatalf("missing worker inventory %v", err)
				}
				bound, err := f.c.store.BoundPod(f.name)
				if err != nil {
					t.Fatal(err)
				}
				if released {
					if f.api.pod != nil || bound != "" || !f.status(t, "").CanRequeue {
						t.Fatal("writer still held")
					}
				} else if f.api.pod != before || bound != f.name || !slices.Contains(before.Metadata.Finalizers, sessionstorage.Finalizer) {
					t.Fatal("released writer before worker absence")
				}
			}
			j.failList = true
			check(false)
			j.failList = false
			if j.worker != nil {
				j.worker.Metadata.Labels = nil
				check(false)
				j.worker = nil
			}
			check(true)
			if f.apply(t, "requeue", "resume", f.status(t, "")).State != "restoring" || j.creates != 1 || j.job != nil {
				t.Fatal("unexpected automatic workload")
			}
			if sendWork(a, "PUT") != 403 {
				t.Fatal("accepted old token")
			}
			j.parent.UID = f.api.pod.Metadata.UID
			j.pendingWorker = false
			if sendWork(a, "PUT") != 201 || j.creates != 2 || sendWork(a, "DELETE") != 204 || sendWork(a, "DELETE") != 204 {
				t.Fatal("fresh launch unavailable")
			}
			// A Job can disappear before its last worker. Even after an
			// ordinary retirement, the worker still blocks a negative answer.
			pod := f.api.pod
			if err := f.api.DeleteWorkspace(t.Context(), pod, true); err != nil {
				t.Fatal(err)
			}
			stoppedContainers(t, pod)
			if err := f.c.writers.retireCandidate(t.Context(), pod); err != nil || f.api.pod != nil || j.worker == nil || j.job != nil {
				t.Fatal("expected a lone worker after retirement")
			}
			q := parking.Request{WorkspaceID: f.call.Workspace}
			checkAvailability := func(want string) {
				t.Helper()
				if got := f.h.parkingResult(t.Context(), "worker", "tools", "status", q, true); got != q.Held(want) {
					t.Fatal(got)
				}
			}
			j.worker.Metadata.Labels = nil
			checkAvailability("authority_unavailable")
			j.worker = nil
			checkAvailability("no_active_instance")
			r, n, err := f.c.parkingRecord(f.name)
			if err != nil || len(r.History) != 2 {
				t.Fatal("missing cycle")
			}
			first, last := r.History[0], r.History[1]
			for _, history := range [][]parking.Operation{
				{last}, {last, first}, {first, first}, {first, {Action: "requeue", ExpectedRevision: last.ExpectedRevision}},
				{first, {Action: "requeue", ID: last.ID, ExpectedRevision: "invalid"}},
				{first, {Action: "requeue", ID: first.ID, ExpectedRevision: last.ExpectedRevision}},
			} {
				r.History = history
				if err := f.c.record(t.Context(), f.name, n, r); err == nil {
					t.Fatal("invalid history written")
				}
				// Inject the invalid record directly to exercise the reader too.
				if err := f.c.store.AppendParking(f.name, n, wireJSON(r)); err != nil {
					t.Fatal(err)
				}
				n++
				checkAvailability("authority_unavailable")
			}
		})
	}
}

func TestTemporaryWorkloadHolds(t *testing.T) {
	for _, tc := range []string{"foreign", "replacement", "lost", "failed", "cancel", "account"} {
		t.Run(tc, func(t *testing.T) {
			f, j, a := newJobs(t)
			j.ambiguous = tc == "lost"
			j.badToken = tc == "account"
			code := sendWork(a, "PUT")
			if j.badToken {
				if code != 401 || j.creates != 0 {
					t.Fatal("bad token accepted")
				}
				return
			}
			if !j.ambiguous && code != 201 {
				t.Fatal(code)
			}
			switch tc {
			case "foreign":
				j.job.Metadata.Owners[0].UID = "other"
				if sendWork(a, "DELETE") != 404 {
					t.Fatal("foreign delete")
				}
			case "replacement":
				j.job.Metadata.UID = "replacement"
				if sendWork(a, "DELETE") != 404 || sendWork(a, "GET") != 404 {
					t.Fatal("adopted a replacement")
				}
			case "lost":
				j.job = nil
				j.worker = nil
			case "failed":
				j.failDelete = true
			case "cancel":
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if err := f.c.streams.stop(ctx, j.parent.UID); err == nil {
					t.Fatal("ignored cancellation")
				}
				return
			}
			s := f.status(t, "")
			if s.CanPark {
				_ = f.apply(t, "park", "pause", s)
			}
			if j.removes != 0 || f.api.deletes != 0 || f.status(t, "").CanRequeue {
				t.Fatal("unsafe cleanup")
			}
		})
	}
}

func TestTemporaryStreamHTTP1(t *testing.T) {
	f, j, a := newJobs(t)
	var compressed bytes.Buffer
	enc := gzip.NewWriter(&compressed)
	_, _ = enc.Write(bytes.Repeat([]byte{'a'}, 4096))
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	upload := newPipe()
	record := &recordInput{testPipe: upload}
	f.c.opener = func(_ context.Context, cmd execstream.PodCommand) (execstream.Socket, error) {
		if cmd.Container != "renderer" || !slices.Equal(cmd.Args, []string{"/render", "read", objectID, "4096"}) {
			return nil, errors.New("bad receiver")
		}
		return record, nil
	}
	w := httptest.NewRecorder()
	a.ServeHTTP(w, workRequest("PUT", bytes.NewReader(compressed.Bytes())))
	if w.Code != 201 || !bytes.Equal(record.Bytes(), compressed.Bytes()) || strings.Contains(w.Body.String(), "expiresAt") {
		t.Fatal("input modified")
	}
	pipe := newPipe()
	f.c.opener = func(_ context.Context, cmd execstream.PodCommand) (execstream.Socket, error) {
		if cmd.Container != "renderer" || !slices.Equal(cmd.Args, j.cfg.Pools["tools"].StreamCommand) {
			return nil, errors.New("bad stream target")
		}
		return pipe, nil
	}
	server := httptest.NewServer(a)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer writer.Close()
	req, err := http.NewRequestWithContext(ctx, "POST", server.URL+"/v1/tasks/"+objectID+"/attach", reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer example")
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.ProtoMajor != 1 || res.StatusCode != 200 || !slices.Equal(res.TransferEncoding, []string{"chunked"}) || res.Header.Get("Content-Type") != "application/octet-stream" {
		t.Fatal("response framing")
	}
	for _, frame := range []string{"abc", "second"} {
		if _, err = io.WriteString(writer, frame); err != nil {
			t.Fatal(err)
		}
		b := make([]byte, len(frame))
		if _, err = io.ReadFull(res.Body, b); err != nil || string(b) != frame {
			t.Fatalf("frame: %v", err)
		}
	}
	// No request EOF. Remote exit must interrupt the blocked reader.
	pipe.replies <- nil
	if tail, err := io.ReadAll(res.Body); err != nil || len(tail) != 0 {
		t.Fatalf("stream end: %v", err)
	}
}

type recordInput struct {
	*testPipe
	data bytes.Buffer
}

func (r *recordInput) Bytes() []byte { return r.data.Bytes() }
func (r *recordInput) Send(ch byte, b []byte) error {
	if ch == 0 {
		r.data.Write(b)
	}
	return r.testPipe.Send(ch, b)
}
func TestTemporaryVolumesAndInit(t *testing.T) {
	t.Run("deferred deletion", func(t *testing.T) {
		pool := strings.Replace(parkingPool, `"emptyDir":{}`, `"ephemeral":{"volumeClaimTemplate":{"spec":{"accessModes":["ReadWriteOnce"]}}}`, 1)
		f := newManual(t, pool)
		if _, err := f.c.Launch(t.Context(), f.call); err != nil {
			t.Fatal(err)
		}
		claim := f.name + "-transient"
		f.api.claims[claim] = temporaryClaim(f.api.pod, claim)
		if r := f.apply(t, "park", "pause", f.status(t, "")); r.State != "parking" {
			t.Fatal(r)
		}
		f.terminate(t, f.api.pod)
		if s := f.status(t, ""); s.CanRequeue || s.State == "parked" {
			t.Fatal("temporary claim still allocated")
		}
		delete(f.api.claims, claim)
		if !f.status(t, "").CanRequeue {
			t.Fatal("absence not recognized")
		}
	})
	t.Run("restartable init", func(t *testing.T) {
		p := strings.Replace(parkingPool, `"podSpec":{`, `"podSpec":{"initContainers":[{"name":"side","image":"side:test","restartPolicy":"Always"}],`, 1)
		f := newManual(t, p)
		if _, err := f.c.Launch(t.Context(), f.call); err != nil {
			t.Fatal(err)
		}
		if f.status(t, "").CanPark {
			t.Fatal("unobserved init writer")
		}
	})
	for _, v := range []string{`{"name":"v","ephemeral":{"volumeClaimTemplate":null}}`, `{"name":"v","unknown":{}}`, `{"name":"v","persistentVolumeClaim":{"claimName":"p"},"emptyDir":{}}`} {
		if _, err := classify(json.RawMessage(v)); err == nil {
			t.Fatal("ambiguous volume")
		}
	}
}
func TestTemporaryInputCancellation(t *testing.T) {
	_, j, a := newJobs(t)
	j.pendingWorker = true
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := workRequest("PUT", strings.NewReader("bytes")).WithContext(ctx)
	end := make(chan int, 1)
	go func() { w := httptest.NewRecorder(); a.ServeHTTP(w, req); end <- w.Code }()
	select {
	case <-j.listed:
	case <-time.After(5 * time.Second):
		t.Fatal("no job")
	}
	cancel()
	if <-end == 201 || j.removes != 1 || j.job != nil {
		t.Fatal("pending worker not canceled")
	}
}

func TestTemporaryTemplate(t *testing.T) {
	if !slices.Equal(literalKeys(json.RawMessage(`{"container":{"env":[{"name":"A","value":"literal"},{"name":"B","valueFrom":{}}]}}`)), []string{"A"}) {
		t.Fatal("incorrect environment")
	}
	_, j, a := newJobs(t)
	for _, path := range []string{"/v1/tasks/name?override=1", "/v1/tasks/a%2Fb", "/v1/tasks/id/custom", "/v1/tasks/../id"} {
		w := httptest.NewRecorder()
		a.ServeHTTP(w, httptest.NewRequest("PUT", path, nil))
		if w.Code != 404 {
			t.Fatal("unexpected route")
		}
	}
	for _, size := range []string{"0", "9000000001", "01", "--arg"} {
		r := workRequest("PUT", nil)
		r.Header.Set("X-Input-Size", size)
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != 400 {
			t.Fatalf("invalid size %s", size)
		}
	}
	if j.creates != 0 {
		t.Fatal("unexpected job")
	}
	cfg := j.cfg
	tmpl := cfg.Pools["tools"]
	tmpl.Volumes = []map[string]any{{"name": "v", "persistentVolumeClaim": map[string]any{"claimName": "data"}}}
	cfg.Pools["tools"] = tmpl
	if cfg.validate(a.c.pools) == nil {
		t.Fatal("persistent worker")
	}
}
