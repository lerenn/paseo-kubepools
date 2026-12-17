//go:build linux

package shadowstorage

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Use a private sparse fixture with markers at both ends and beyond 4 GiB.
// This proves logical extent preservation, not throughput or physical capacity.
func TestEightGiBCache(t *testing.T) {
	root, err := os.MkdirTemp("/dev/shm", "shadow-cache-")
	must(t, err)
	defer os.RemoveAll(root)
	f := &fixture{store: Store{root, func() uint64 { return 5 }}, o: ideal("stack", "idle")}
	f.seed(t)
	must(t, f.store.Initialize())
	const size int64 = 8 << 30
	const cache = "go-cache/go-cache/data"
	offsets := []int64{0, 4<<30 + 123, size - 1}
	file, err := os.OpenFile(filepath.Join(f.source(), cache), os.O_WRONLY|os.O_TRUNC, 0600)
	must(t, err)
	for i, offset := range offsets {
		_, err = file.WriteAt([]byte{byte(i + 1)}, offset)
		must(t, err)
	}
	must(t, file.Close())
	f.measure(t)
	f.advance(t, "bound")
	r := f.read(t)
	for _, image := range []string{r.Source, r.CheckpointID, r.Candidate} {
		data, err := os.Open(filepath.Join(root, image, cache))
		must(t, err)
		st, err := data.Stat()
		must(t, err)
		if st.Size() != size {
			t.Fatal("cache truncated")
		}
		for i, offset := range offsets {
			b := make([]byte, 1)
			_, err = data.ReadAt(b, offset)
			must(t, err)
			if b[0] != byte(i+1) {
				t.Fatal("cache marker lost")
			}
		}
		must(t, data.Close())
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0"}
	data, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %v: %s (%v)", args, data, err)
	}
	return string(data)
}

func dirtyRepo(t *testing.T, dir string) {
	must(t, os.MkdirAll(dir, 0700))
	git(t, dir, "init", "--quiet")
	write(t, filepath.Join(dir, "tracked"), "initial")
	write(t, filepath.Join(dir, ".gitignore"), "ignored\n")
	git(t, dir, "add", "tracked", ".gitignore")
	git(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "fixture")
	write(t, filepath.Join(dir, "tracked"), "staged")
	git(t, dir, "add", "tracked")
	write(t, filepath.Join(dir, "tracked"), "unstaged")
	write(t, filepath.Join(dir, "ignored"), "ignored")
	write(t, filepath.Join(dir, "untracked"), "untracked")
	must(t, os.Chmod(filepath.Join(dir, "untracked"), 0700))
	must(t, os.Symlink("tracked", filepath.Join(dir, "link")))
}

func TestDirtyNestedRestore(t *testing.T) {
	f := fresh(t, "stack", "gated")
	for _, name := range []string{"git-logs", "git-worktrees", "git-admin-logs", "git-submodule-logs"} {
		f.o.addGit(name)
	}
	f.seed(t)
	const work = "home/worktree"
	src := filepath.Join(f.source(), work)
	dirtyRepo(t, src)
	dirtyRepo(t, filepath.Join(src, "nested"))
	write(t, filepath.Join(f.source(), "home", "home", "decisions"), "sealed history")
	f.measure(t)
	f.advance(t, "bound")
	r := f.read(t)
	for _, name := range []string{".", "nested"} {
		for _, image := range []string{r.Source, r.CheckpointID, r.Candidate} {
			dir := filepath.Join(f.store.Root, image, work, name)
			status := git(t, dir, "status", "--porcelain", "--ignored")
			for _, line := range []string{"MM tracked", "!! ignored", "?? untracked", "?? link"} {
				if !strings.Contains(status, line) {
					t.Fatalf("lost %s in %s", line, status)
				}
			}
			if git(t, dir, "show", ":tracked") != "staged" {
				t.Fatal("index changed")
			}
			link, err := os.Readlink(filepath.Join(dir, "link"))
			must(t, err)
			st, err := os.Stat(filepath.Join(dir, "untracked"))
			must(t, err)
			if link != "tracked" || st.Mode().Perm() != 0700 {
				t.Fatal("mode or symlink changed")
			}
		}
	}
	if f.store.Lookup(f.q).Status != "bound" {
		t.Fatal("read changed restored tree")
	}
}

func TestMissingStorage(t *testing.T) {
	for _, where := range []string{"source", "checkpoint", "candidate"} {
		for name := range ideal("stack", "idle").Volumes {
			t.Run(where+"/"+name, func(t *testing.T) {
				f := fresh(t, "stack", "idle")
				f.advance(t, "verified")
				r := f.read(t)
				dir := map[string]string{"source": r.Source, "checkpoint": r.CheckpointID, "candidate": r.Candidate}[where]
				must(t, os.Rename(filepath.Join(f.store.Root, dir, name), filepath.Join(f.store.Root, "offline")))
				_, err := f.store.Bind(f.q)
				held(t, err)
				unknown(t, f.store.Lookup(f.q))
			})
		}
	}
}

func TestOnDiskDrift(t *testing.T) {
	for name, change := range map[string]func(*testing.T, string){
		"mode":       func(t *testing.T, d string) { must(t, os.Chmod(filepath.Join(d, "home/worktree/data"), 0700)) },
		"symlink":    func(t *testing.T, d string) { must(t, os.Symlink("data", filepath.Join(d, "home/worktree/new-link"))) },
		"native":     func(t *testing.T, d string) { write(t, filepath.Join(d, "sessions/sessions/native.json"), "{}") },
		"transcript": func(t *testing.T, d string) { write(t, filepath.Join(d, "sessions/sessions/transcript"), "other tail") },
		"cache":      func(t *testing.T, d string) { write(t, filepath.Join(d, "go-cache/go-cache/data"), "changed") },
		"metadata":   func(t *testing.T, d string) { write(t, filepath.Join(d, "home/worktree/nested/.git/index"), "changed") },
		"unlisted":   func(t *testing.T, d string) { write(t, filepath.Join(d, "unknown/data"), "changed") },
	} {
		for _, stage := range []string{"sealed", "verified", "bound"} {
			t.Run(stage+"/"+name, func(t *testing.T) {
				f := fresh(t, "stack", "idle")
				f.advance(t, stage)
				if stage == "sealed" {
					change(t, f.source())
					f.o.refresh()
					must(t, f.store.Observe(f.cycle.ID, f.o))
					held(t, f.store.Retire(f.cycle, f.o.Fence))
					return
				}
				change(t, filepath.Join(f.store.Root, f.read(t).Candidate))
				_, err := f.store.Bind(f.q)
				held(t, err)
				unknown(t, f.store.Lookup(f.q))
			})
		}
	}
}

func TestUnrepresentableFiles(t *testing.T) {
	for _, name := range []string{"fifo", "link", "alias"} {
		f := fresh(t, "standard", "idle")
		target := filepath.Join(f.source(), "home/worktree/foreign")
		switch name {
		case "fifo":
			must(t, syscall.Mkfifo(target, 0600))
		case "link":
			must(t, os.Symlink("/outside", target))
		case "alias":
			must(t, os.Link(filepath.Join(f.source(), "home/worktree/data"), target))
		}
		_, err := f.store.Seal(f.o, nil)
		held(t, err)
	}
}

func TestNativeMismatchEvenWithNewDigests(t *testing.T) {
	for _, name := range []string{"native.json", "transcript"} {
		f := fresh(t, "standard", "idle")
		path := filepath.Join(f.source(), "sessions/sessions", name)
		must(t, os.WriteFile(path, []byte("different"), 0600))
		f.measure(t)
		_, err := f.store.Seal(f.o, nil)
		held(t, err)
	}
}

func TestLinkChainContainment(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		safe         bool
	}{
		{"inside", "back/worktree/data", true},
		{"cross-volume", "back/../sessions/sessions/transcript", false},
		{"dangling", "back/missing", false},
		{"cycle", "link", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fresh(t, "standard", "idle")
			root := filepath.Join(f.source(), "home")
			dir := filepath.Join(root, "worktree")
			must(t, os.Symlink("..", filepath.Join(dir, "back")))
			must(t, os.Symlink(tc.target, filepath.Join(dir, "link")))
			// Measure the modified inventory from scratch. A stale digest alone
			// would hide a link that looks local until an earlier link is resolved.
			sum, err := tree(root, "")
			if !tc.safe {
				held(t, err)
				return
			}
			must(t, err)
			v := f.o.Volumes["home"]
			v.Contents = sum
			f.o.Volumes["home"] = v
			f.advance(t, "bound")
			base := filepath.Join(f.store.Root, f.read(t).Candidate, "home", "worktree")
			got, err := filepath.EvalSymlinks(filepath.Join(base, "link"))
			must(t, err)
			if got != filepath.Join(base, "data") {
				t.Fatal("restored link points outside candidate")
			}
		})
	}
}
