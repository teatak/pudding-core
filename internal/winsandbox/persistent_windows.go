package winsandbox

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/teatak/pudding-core/internal/home"
	"golang.org/x/sys/windows"
)

// File IDs distinguish a registered directory from a different directory
// that later occupies the same path.
type directoryID struct {
	Volume uint32
	Index  uint64
}

func openDirectory(path string) (windows.Handle, directoryID, error) {
	if !filepath.IsAbs(path) || len(filepath.VolumeName(path)) != 2 || filepath.Dir(path) == path {
		return 0, directoryID{}, fmt.Errorf("expected a local directory below a drive root: %q", path)
	}
	volume, err := windows.UTF16PtrFromString(filepath.VolumeName(path) + "\\")
	if err != nil || windows.GetDriveType(volume) != windows.DRIVE_FIXED {
		return 0, directoryID{}, fmt.Errorf("sandbox root must be on a local fixed drive: %q", path)
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, directoryID{}, err
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, directoryID{}, fmt.Errorf("open sandbox root %q: %w", path, err)
	}
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(h, &info); err == nil && info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != windows.FILE_ATTRIBUTE_DIRECTORY {
		err = errors.New("sandbox root must be a real directory")
	}
	if err != nil {
		windows.CloseHandle(h)
		return 0, directoryID{}, err
	}
	// Mapped drives can alias a directory which was excluded by Open.
	// Verify the actual object before giving MXC a path.
	buf := make([]uint16, 32768)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil || n >= uint32(len(buf)) || !strings.EqualFold(windows.UTF16ToString(buf[:n]), "\\\\?\\"+path) {
		windows.CloseHandle(h)
		return 0, directoryID{}, fmt.Errorf("cannot verify sandbox directory %q", path)
	}
	return h, directoryID{info.VolumeSerialNumber, uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}, nil
}

const sandboxData = "windows-mxc"

// Only the host owns this record. MXC receives access to the cache
// subdirectory and the project, never to the record or its parent.
type projectRecord struct {
	dir   string
	Nonce string
	Roots []string
	IDs   []directoryID // roots in order, then the cache
}

func (r *projectRecord) cachePath() string {
	return filepath.Join(r.dir, "go-"+r.Nonce)
}

func (r *projectRecord) file() string { return filepath.Join(r.dir, "cache.json") }

func (r *projectRecord) removeCache() error {
	path := r.cachePath()
	h, id, err := openDirectory(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := windows.CloseHandle(h); err != nil {
		return err
	}
	if id != r.IDs[len(r.Roots)] {
		return errors.New("Windows sandbox build cache was replaced")
	}
	return os.RemoveAll(path)
}

func readProject(homeDir, key string, create bool) (*projectRecord, error) {
	hash := sha256.Sum256([]byte(key))
	parts := []string{"runtime", sandboxData, fmt.Sprintf("%x", hash[:16])}
	r := &projectRecord{dir: filepath.Join(homeDir, filepath.Join(parts...))}
	if create {
		if err := os.MkdirAll(r.dir, 0700); err != nil {
			return nil, err
		}
	}
	root, err := home.OpenExistingArtifactRoot(homeDir, parts...)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	data, err := root.ReadFile("cache.json")
	if errors.Is(err, os.ErrNotExist) && create {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, r); err != nil {
		return nil, err
	}
	if r.Nonce == "" || strings.Trim(r.Nonce, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" || len(r.Roots) == 0 || len(r.IDs) != len(r.Roots)+1 {
		return nil, errors.New("invalid Windows command sandbox project record")
	}
	return r, nil
}

func (r *projectRecord) save() error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(r.file(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return errors.Join(err, os.Remove(r.file()))
	}
	return nil
}

type Projects struct {
	mu     sync.Mutex
	active map[string]*buildCache
}

type buildCache struct {
	*projectRecord
	key     string
	users   int
	revoked bool
}

// Bind the cache to both the registered roots and their file identities.
// A replacement project at the same path must not consume prior build outputs.
func (p *Projects) acquire(homeDir, key string, roots []string, ids []directoryID) (*buildCache, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	g := p.active[key]
	if g == nil {
		r, err := readProject(homeDir, key, true)
		if err != nil {
			return nil, err
		}
		if r.Nonce == "" {
			r.Nonce = rand.Text()
			r.Roots = roots
			if err = os.Mkdir(r.cachePath(), 0700); err != nil {
				return nil, err
			}
			h, id, err := openDirectory(r.cachePath())
			if err != nil {
				return nil, errors.Join(err, os.Remove(r.cachePath()))
			}
			windows.CloseHandle(h)
			r.IDs = append(ids, id)
			if err := r.save(); err != nil {
				return nil, errors.Join(err, os.Remove(r.cachePath()))
			}
		}
		g = &buildCache{projectRecord: r, key: key}
	}
	if !slices.Equal(g.Roots, roots) || !slices.Equal(g.IDs[:len(g.Roots)], ids) {
		return nil, errors.New("Windows sandbox project directory changed")
	}
	if p.active == nil {
		p.active = make(map[string]*buildCache)
	}
	g.users++
	p.active[key] = g
	return g, nil
}

func (p *Projects) release(g *buildCache) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	g.users--
	if g.users == 0 {
		if g.revoked {
			return g.removeCache()
		}
		delete(p.active, g.key)
	}
	return nil
}

// A running process keeps its old cache until it exits. Future commands
// get a different cache even when the roots change back to the same paths.
func (p *Projects) RemoveProject(homeDir, key string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, err := readProject(homeDir, key, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = os.Remove(r.file()); err != nil {
		return err
	}
	if g := p.active[key]; g != nil {
		delete(p.active, key)
		g.revoked = true
		return nil
	}
	return r.removeCache()
}
