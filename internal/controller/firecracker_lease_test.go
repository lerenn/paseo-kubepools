package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
)

type leaseTestClient struct {
	firecrackerAPIClient
	current      *leadership.FirecrackerJob
	beforeDelete func()
}

func (c *leaseTestClient) GetFirecrackerJob(context.Context, string) (*leadership.FirecrackerJob, error) {
	return c.current, nil
}

func (c *leaseTestClient) ListLeasedFirecrackerJobs(context.Context, string) ([]leadership.FirecrackerJob, error) {
	if c.current == nil {
		return nil, nil
	}
	return []leadership.FirecrackerJob{*c.current}, nil
}

func (c *leaseTestClient) DeleteExpiredFirecrackerJob(_ context.Context, job *leadership.FirecrackerJob) error {
	if c.beforeDelete != nil {
		c.beforeDelete()
	}
	if c.current == nil || c.current.Metadata.UID != job.Metadata.UID || c.current.Metadata.ResourceVersion != job.Metadata.ResourceVersion {
		return leadership.ErrConflict
	}
	c.current = nil
	return nil
}

func TestFirecrackerReaperFencesRenewalAndPreservesLegacyJobs(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	owner := &leadership.SandboxPod{}
	owner.Metadata.Name, owner.Metadata.UID = "sandbox", "owner-uid"
	owner.Metadata.Labels = map[string]string{managedLabel: managedBy, instanceLabel: "controller", principalLabel: "principal"}
	owner.Metadata.Owners = []leadership.Owner{{UID: "service-uid"}}
	pods := &deletionTestClient{pod: owner}
	newAPI := func(client *leaseTestClient) firecrackerAPI {
		return firecrackerAPI{controller: &Controller{client: pods, writers: writerManager{serviceName: "controller", serviceUID: "service-uid"}}, client: client}
	}
	job := &leadership.FirecrackerJob{Metadata: leadership.Metadata{
		Name: "fc-job", UID: "job-uid", ResourceVersion: "1",
		Labels: map[string]string{podspec.FirecrackerWorkspaceLabel: owner.Metadata.UID},
		Owners: []leadership.Owner{{Kind: "Pod", Name: owner.Metadata.Name, UID: owner.Metadata.UID}},
	}}
	client := &leaseTestClient{current: job}
	if err := newAPI(client).reapJob(ctx, job, now); err != nil || client.current == nil {
		t.Fatalf("legacy Job must be left alone: %v", err)
	}
	job.Metadata.Labels[firecrackerLeaseLabel] = "true"
	job.Metadata.Annotations = map[string]string{firecrackerExpiryAnnotation: now.Add(-time.Minute).Format(time.RFC3339Nano)}
	client.beforeDelete = func() {
		renewed := *job
		renewed.Metadata.ResourceVersion = "2"
		renewed.Metadata.Annotations = map[string]string{firecrackerExpiryAnnotation: now.Add(time.Hour).Format(time.RFC3339Nano)}
		client.current = &renewed
	}
	if err := newAPI(client).reapJob(ctx, job, now); !errors.Is(err, leadership.ErrConflict) || client.current == nil {
		t.Fatalf("a successful concurrent renewal must win against a stale delete: %v", err)
	}
	client.beforeDelete = nil
	if err := newAPI(client).reapJob(ctx, client.current, now); err != nil || client.current == nil {
		t.Fatalf("a successor must observe the persisted renewal: %v", err)
	}
	owner.Metadata.UID = "replacement-owner"
	if err := newAPI(client).reapJob(ctx, client.current, now.Add(2*time.Hour)); err != nil || client.current == nil {
		t.Fatalf("the old owner UID must not be impersonated by its replacement: %v", err)
	}
	owner.Metadata.UID = "owner-uid"
	if err := newAPI(client).reapJob(ctx, client.current, now.Add(2*time.Hour)); err != nil || client.current != nil {
		t.Fatalf("a successor must reap the expired Job: %v", err)
	}
	if err := newAPI(client).reapExpired(ctx); err != nil {
		t.Fatal(err)
	}
}

type leaseTestLeader struct{ stubLeader }

func (*leaseTestLeader) WorkspaceDraining(string) bool { return false }
func (*leaseTestLeader) ExecStarted(string) func()     { return func() {} }

func (c *leaseTestClient) ReviewFirecrackerToken(_ context.Context, token string) (leadership.PodIdentity, error) {
	return leadership.PodIdentity{Name: "sandbox", UID: token}, nil
}

func (c *leaseTestClient) RenewFirecrackerJob(_ context.Context, job *leadership.FirecrackerJob, label, annotation, expiry string) (*leadership.FirecrackerJob, error) {
	job.Metadata.Labels[label] = "true"
	job.Metadata.Annotations[annotation] = expiry
	return job, nil
}

func TestFirecrackerKeepAliveUsesBoundOwnerAndReportsExpiry(t *testing.T) {
	owner := &leadership.SandboxPod{}
	owner.Metadata.Name, owner.Metadata.UID = "sandbox", "owner-uid"
	owner.Metadata.Labels = map[string]string{managedLabel: managedBy, instanceLabel: "controller", principalLabel: "principal"}
	owner.Metadata.Owners = []leadership.Owner{{UID: "service-uid"}}
	owner.Metadata.Annotations = map[string]string{profileAnnotation: "stack"}
	leader := &leaseTestLeader{stubLeader{accept: true}}
	client := &leaseTestClient{current: &leadership.FirecrackerJob{
		Metadata: leadership.Metadata{
			Name: podspec.FirecrackerJobName(owner.Metadata.UID, "guest"), UID: "job-uid", ResourceVersion: "1",
			Labels:      map[string]string{podspec.FirecrackerWorkspaceLabel: owner.Metadata.UID},
			Annotations: map[string]string{},
			Owners:      []leadership.Owner{{Kind: "Pod", Name: owner.Metadata.Name, UID: owner.Metadata.UID}},
		},
	}}
	api := firecrackerAPI{client: client, controller: &Controller{
		leader: leader, client: &deletionTestClient{pod: owner},
		writers:    writerManager{serviceName: "controller", serviceUID: "service-uid"},
		profiles:   map[string]controllerProfile{"stack": {firecrackerImage: "image"}},
		principals: map[string]Principal{"principal": {Profiles: []string{"stack"}}},
	}}
	for _, tc := range []struct {
		token  string
		status int
	}{
		{"", http.StatusUnauthorized}, {"different-owner", http.StatusForbidden}, {owner.Metadata.UID, http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodPatch, "/v1/guests/guest", nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		res := httptest.NewRecorder()
		api.ServeHTTP(res, req)
		if res.Code != tc.status || leader.active != 0 {
			t.Fatalf("token %q: status %d, held mutations %d, body %s", tc.token, res.Code, leader.active, res.Body)
		}
		if res.Code == http.StatusOK && !strings.Contains(res.Body.String(), "expiresAt") {
			t.Fatalf("renewal did not report expiry: %s", res.Body)
		}
	}
	client.current.Metadata.Annotations[firecrackerExpiryAnnotation] = time.Now().Add(-time.Minute).Format(time.RFC3339Nano)
	req := httptest.NewRequest(http.MethodPatch, "/v1/guests/guest", nil)
	req.Header.Set("Authorization", "Bearer "+owner.Metadata.UID)
	res := httptest.NewRecorder()
	api.ServeHTTP(res, req)
	if res.Code != http.StatusGone {
		t.Fatalf("expired guest was not refused: %d %s", res.Code, res.Body)
	}
}
