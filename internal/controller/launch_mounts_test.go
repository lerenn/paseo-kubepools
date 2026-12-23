package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

type mountStore struct {
	record *leadership.ConfigMap
	writes int
}

func (s *mountStore) GetConfigMap(context.Context, string) (*leadership.ConfigMap, error) {
	return s.record, nil
}

func (s *mountStore) UpdateConfigMap(_ context.Context, old *leadership.ConfigMap, data map[string]string) (*leadership.ConfigMap, error) {
	if old != s.record {
		return nil, leadership.ErrConflict
	}
	s.record = &leadership.ConfigMap{Data: data}
	s.writes++
	return s.record, nil
}

func (s *mountStore) connect(t *testing.T, f *manualFixture) {
	t.Helper()
	grant := f.c.principals[f.call.Principal]
	grant.MountEditors = []string{f.call.Pool}
	f.c.principals[f.call.Principal] = grant
	f.c.mounts.name, f.c.mounts.client = "selections", s
	if err := f.c.mounts.reload(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func editMount(t *testing.T, f *manualFixture, index int, on bool) error {
	t.Helper()
	q := f.call
	m := f.c.pools[q.Pool].optional[index]
	q.Body = map[string]json.RawMessage{"id": wireJSON(m.ID), "revision": wireJSON(revision(m)), "enabled": wireJSON(on)}
	_, err := f.c.SetMounts(t.Context(), q)
	return err
}

func optionalPool(shared bool) string {
	options := `"docs":{"claimName":"books","subPath":"manuals","mountPath":"/home/paseo/mounts/manuals"}`
	if shared {
		options += `,"notes":{"claimName":"books","subPath":"notes","mountPath":"/home/paseo/mounts/notes","access":"rw"}`
	}
	return strings.Replace(parkingPool, `"container":`, `"optionalMounts":{`+options+`},"container":`, 1)
}

func addBooks(f *manualFixture) {
	q := *f.api.claims["data"]
	q.Metadata.Name, q.Metadata.UID, q.Spec.VolumeName = "books", "uid-books", "volume-books"
	f.api.claims["books"] = &q
}

func mountFixture(t *testing.T, shared bool) (*manualFixture, *relaunchAPI, *mountStore) {
	t.Helper()
	f, a := relaunchFixture(t, optionalPool(shared))
	addBooks(f)
	s := &mountStore{record: &leadership.ConfigMap{}}
	s.connect(t, f)
	return f, a, s
}

func requireEdit(t *testing.T, f *manualFixture, index int, on bool) {
	t.Helper()
	if err := editMount(t, f, index, on); err != nil {
		t.Fatal(err)
	}
}

func TestAssignmentMountEdit(t *testing.T) {
	for _, warm := range []bool{false, true} {
		for _, enable := range []bool{false, true} {
			for _, phase := range []string{"live", "terminating", "retired"} {
				t.Run(fmt.Sprintf("warm-%t/enable-%t/%s", warm, enable, phase), func(t *testing.T) {
					f, a, s := mountFixture(t, false)
					if !enable {
						requireEdit(t, f, 0, true)
					}
					if warm {
						standby(t, f)
					}
					f.launch(t)
					p := a.pod
					old, _, err := f.c.parkingRecord(f.name)
					if err != nil || !old.Launch.pinned() || (old.Launch.Warm != nil) != warm {
						t.Fatal("launch", err)
					}
					if phase != "live" {
						if _, err := f.c.Stop(t.Context(), f.call); err != nil {
							t.Fatal(err)
						}
					}
					if phase == "retired" {
						finishStop(t, f, p)
					}
					before, n := f.journal(t)
					requireEdit(t, f, 0, enable)
					f.restart(t)
					s.connect(t, f)
					if phase == "live" {
						body := wireJSON(p)
						if _, err := f.c.Status(t.Context(), f.call); err != nil {
							t.Fatal(err)
						}
						f.launch(t)
						if !bytes.Equal(body, wireJSON(a.pod)) {
							t.Fatal("mutated running writer")
						}
						// An invalid stream cannot run a command. It must reach admission
						// using the original assignment even after an optional edit.
						admitted := false
						_ = f.c.Exec(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil), f.call, func() { admitted = true })
						if !admitted {
							t.Fatal("original Exec blocked")
						}
						observed := f.status(t, "")
						if observed.CanPark {
							t.Fatal("used new mounts to authorize Park")
						}
						f.rejectPark(t, observed.Revision)
						if _, err := f.c.Stop(t.Context(), f.call); err != nil {
							t.Fatal(err)
						}
					}
					if phase != "retired" {
						finishStop(t, f, p)
					}
					if after, m := f.journal(t); m != n || !bytes.Equal(before, after) {
						t.Fatal("rewrote prior proof")
					}
					if warm {
						standby(t, f)
					}
					f.launch(t)
					now, _, err := f.c.parkingRecord(f.name)
					_, mounted := now.Launch.Claims["books"]
					if err != nil || mounted != enable || old.Launch.Session != now.Launch.Session || old.Launch.PodUID == now.Launch.PodUID || old.Launch.Shape == now.Launch.Shape || !f.status(t, "").CanPark || (now.Launch.Warm != nil) != warm {
						t.Fatal("did not transition to approved render", err)
					}
				})
			}
		}
	}
}

func TestSharedOptionalApproval(t *testing.T) {
	for _, change := range []string{"valid", "forged-body", "absent", "wrong", "reordered", "duplicate", "unapproved", "same-claim-new-uid", "removed-new-uid", "rename", "changed-path", "ambiguous-edit", "parked-edit", "revoked-editor"} {
		t.Run(change, func(t *testing.T) {
			f, a, s := mountFixture(t, true)
			requireEdit(t, f, 0, true)
			requireEdit(t, f, 1, true)
			options := f.c.pools["tools"].optional
			expected := []string{revision(options[0]), revision(options[1])}
			f.call.Body[approvalKey] = wireJSON([]string{"caller", expected[1]})
			f.launch(t)
			r, n, err := f.c.parkingRecord(f.name)
			if err != nil || !bytes.Equal(r.Launch.Request[approvalKey], wireJSON(expected)) || len(r.Launch.Claims) != 4 || !f.status(t, "").CanPark {
				t.Fatal("caller data persisted or wrong selection", err)
			}
			if change == "forged-body" {
				clean, _, _ := mountFixture(t, true)
				clean.call.Body[approvalKey] = wireJSON(expected)
				clean.launch(t)
				raw, _ := clean.journal(t)
				if bytes.Contains(raw, []byte(approvalKey)) || bytes.Contains(raw, []byte("books")) || !clean.status(t, "").CanPark {
					t.Fatal("caller supplied launch evidence")
				}
				return
			}
			if change == "parked-edit" {
				f.park(t)
			} else {
				stopWriter(t, f)
			}
			if change == "ambiguous-edit" {
				delete(r.Launch.Request, approvalKey)
				if err := f.c.record(t.Context(), f.name, n, r); err != nil {
					t.Fatal(err)
				}
			}
			if change == "revoked-editor" {
				grant := f.c.principals[f.call.Principal]
				grant.MountEditors = nil
				f.c.principals[f.call.Principal] = grant
			}
			if change == "parked-edit" || change == "ambiguous-edit" || change == "revoked-editor" {
				before, n := f.journal(t)
				saved, writes := s.record, s.writes
				err := editMount(t, f, 1, false)
				var refused *Refusal
				want := 409
				if change == "revoked-editor" {
					want = 403
				}
				if !errors.As(err, &refused) || refused.Status != want || saved != s.record || s.writes != writes {
					t.Fatal("unsafe edit persisted", err)
				}
				if after, m := f.journal(t); m != n || !bytes.Equal(before, after) {
					t.Fatal("edit changed journal")
				}
				if change == "parked-edit" && !f.status(t, "").CanRequeue {
					t.Fatal("requeue stranded")
				}
				return
			}
			requireEdit(t, f, 1, false)
			if change == "removed-new-uid" {
				requireEdit(t, f, 0, false)
			}
			switch change {
			case "valid":
				f.restart(t)
				s.connect(t, f)
				f.launch(t)
				now, _, err := f.c.parkingRecord(f.name)
				if err != nil || !bytes.Equal(now.Launch.Request[approvalKey], wireJSON(expected[:1])) || now.Launch.Session != r.Launch.Session || !f.status(t, "").CanPark {
					t.Fatal("did not retain exact first approval", err)
				}
				return
			case "absent":
				delete(r.Launch.Request, approvalKey)
			case "wrong":
				r.Launch.Request[approvalKey] = wireJSON(expected[:1])
			case "reordered":
				slices.Reverse(expected)
				r.Launch.Request[approvalKey] = wireJSON(expected)
			case "duplicate":
				r.Launch.Request[approvalKey] = wireJSON(append(expected, expected[1]))
			case "unapproved":
				r.Launch.Request[approvalKey] = wireJSON([]string{strings.Repeat("a", 64)})
			case "same-claim-new-uid", "removed-new-uid":
				a.claims["books"].Metadata.UID = "different"
			case "rename":
				options[1].ID = "replaced"
			case "changed-path":
				options[1].SubPath = "changed"
			}
			if err := f.c.record(t.Context(), f.name, n, r); err != nil {
				t.Fatal(err)
			}
			holdRelaunch(t, f, a)
		})
	}
}

func TestLegacyDedicatedOptionalClaim(t *testing.T) {
	f, a, s := mountFixture(t, false)
	requireEdit(t, f, 0, true)
	f.launch(t)
	r, n, err := f.c.parkingRecord(f.name)
	if err != nil {
		t.Fatal(err)
	}
	// An existing receipt has only a dedicated claim and an exact Pod hash.
	delete(r.Launch.Request, approvalKey)
	if err := f.c.record(t.Context(), f.name, n, r); err != nil {
		t.Fatal(err)
	}
	requireEdit(t, f, 0, false)
	f.restart(t)
	s.connect(t, f)
	stopWriter(t, f)
	f.launch(t)
	now, _, err := f.c.parkingRecord(f.name)
	if err != nil || now.Launch.Session != r.Launch.Session || len(now.Launch.Claims) != 3 || a.creates != 2 || !f.status(t, "").CanPark {
		t.Fatal("valid dedicated legacy claim failed", err)
	}
}
