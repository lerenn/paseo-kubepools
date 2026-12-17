//go:build linux

package shadowstorage

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"
)

var errStorage = errors.New("incomplete or changed shadow storage")

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func directory(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

// All paths are private, trusted fixture roots. Only accepted role names
// are used to construct paths. Copy links as links and keep their resolution within a volume.
func checkTree(root string, s Snapshot) error {
	if !directory(root) {
		return errStorage
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != len(s.Volumes) {
		return errStorage
	}
	for name, v := range s.Volumes {
		got, err := tree(filepath.Join(root, name), "")
		if err != nil || got != v.Contents {
			return errStorage
		}
	}
	for _, m := range s.Mounts {
		if !directory(filepath.Join(root, m.Volume, m.Source)) {
			return errStorage
		}
	}
	slot := filepath.Join(root, "sessions", "sessions")
	for _, file := range []string{"native.json", "transcript"} {
		st, err := os.Lstat(filepath.Join(slot, file))
		if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
			return errStorage
		}
	}
	expected, err := json.Marshal(s.Native)
	if err != nil {
		return err
	}
	actual, err := os.ReadFile(filepath.Join(slot, "native.json"))
	if err != nil || !bytes.Equal(actual, expected) {
		return errStorage
	}
	f, err := os.Open(filepath.Join(slot, "transcript"))
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil || !bytes.Equal(h.Sum(nil), s.Native.Transcript[:]) {
		return errStorage
	}
	return nil
}

// Build a fresh immutable candidate. No process may use it until a journal
// commit publishes its name. Interrupted copies remain unreferenced.
func cloneTree(root, source string, s Snapshot) (string, error) {
	if err := checkTree(source, s); err != nil {
		return "", err
	}
	dst, err := os.MkdirTemp(root, "image-")
	if err != nil {
		return "", err
	}
	for name, v := range s.Volumes {
		sum, err := tree(filepath.Join(source, name), filepath.Join(dst, name))
		if err != nil || sum != v.Contents {
			return "", errStorage
		}
	}
	if err = syncDir(dst); err != nil {
		return "", err
	}
	if err = syncDir(root); err != nil {
		return "", err
	}
	if err = checkTree(dst, s); err != nil {
		return "", err
	}
	return filepath.Base(dst), nil
}

// Hash paths, file types, modes, link targets and logical contents in sorted
// order, optionally copying them. Unrepresentable objects veto the whole tree.
func tree(root, dst string) (Digest, error) {
	return project(root, dst, nil)
}

func project(root, dst string, omit func(string) bool) (Digest, error) {
	if !directory(root) {
		return Digest{}, errStorage
	}
	volume, err := os.OpenRoot(root)
	if err != nil {
		return Digest{}, err
	}
	defer volume.Close()
	h := sha256.New()
	var dirs []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, path)
		if err != nil || !utf8.ValidString(name) {
			return errStorage
		}
		if omit != nil && !d.IsDir() && omit(name) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		if mode&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			return errStorage
		}
		fmt.Fprintf(h, "%q %o ", name, mode)
		target := ""
		if dst != "" {
			target = filepath.Join(dst, name)
		}
		switch {
		case mode.IsDir():
			if target != "" {
				if err := os.Mkdir(target, 0700); err != nil {
					return err
				}
				dirs = append(dirs, name)
			}
		case mode.IsRegular():
			if info.Sys().(*syscall.Stat_t).Nlink != 1 {
				return errStorage
			}
			if err := regular(h, path, target, info); err != nil {
				return err
			}
		case mode&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil || filepath.IsAbs(link) || !filepath.IsLocal(filepath.Join(filepath.Dir(name), link)) || !utf8.ValidString(link) {
				return errStorage
			}
			// Resolve the entire chain within this physical volume. Cleaning
			// the link text alone misses ".." following a directory link.
			if _, err := volume.Stat(name); err != nil {
				return errStorage
			}
			fmt.Fprintf(h, "%q", link)
			if target != "" {
				return os.Symlink(link, target)
			}
		default:
			return errStorage
		}
		return nil
	})
	if err != nil {
		return Digest{}, err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		path := filepath.Join(dst, dirs[i])
		info, err := os.Lstat(filepath.Join(root, dirs[i]))
		if err != nil {
			return Digest{}, err
		}
		if err = os.Chmod(path, info.Mode().Perm()); err != nil {
			return Digest{}, err
		}
		if err = syncDir(path); err != nil {
			return Digest{}, err
		}
	}
	return Digest(h.Sum(nil)), nil
}

// Hash nonzero blocks with their offsets. This preserves holes in an 8 GiB
// sparse cache without treating different physical extent layouts as drift.
func regular(h io.Writer, path, target string, info fs.FileInfo) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	var out *os.File
	if target != "" {
		out, err = os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer out.Close()
		if err = out.Truncate(info.Size()); err != nil {
			return err
		}
	}
	const block = 64 << 10
	var data [block]byte
	fmt.Fprintf(h, "%d ", info.Size())
	sparse := info.Size() > block
	for off := int64(0); off < info.Size(); off += block {
		if sparse {
			const seekData = 3 // Linux SEEK_DATA
			next, err := syscall.Seek(int(in.Fd()), off, seekData)
			if errors.Is(err, syscall.ENXIO) {
				break
			}
			if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EOPNOTSUPP) {
				sparse = false
			} else if err != nil {
				return err
			} else {
				if next < off || next >= info.Size() {
					return errStorage
				}
				off = next / block * block
			}
		}
		b := data[:min(int64(block), info.Size()-off)]
		if _, err = in.ReadAt(b, off); err != nil {
			return err
		}
		if len(bytes.Trim(b, "\x00")) == 0 {
			continue
		}
		fmt.Fprintf(h, "%d:%x ", off, sha256.Sum256(b))
		if out != nil {
			if _, err = out.WriteAt(b, off); err != nil {
				return err
			}
		}
	}
	fmt.Fprint(h, ";")
	if out != nil {
		if err = out.Chmod(info.Mode().Perm()); err != nil {
			return err
		}
		return out.Sync()
	}
	return nil
}

func image(name string) bool {
	return filepath.IsLocal(name) && filepath.Base(name) == name && strings.HasPrefix(name, "image-")
}
