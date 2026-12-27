// Package store keeps sesh's encrypted objects. Objects have structured
// names like "v1/s/<id>"; a store never sees anything but ciphertext.
package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// ErrNotFound is returned by Get when no object has the name.
var ErrNotFound = errors.New("not found")

// Store holds encrypted objects by name.
type Store interface {
	Put(ctx context.Context, name string, data []byte) error
	Get(ctx context.Context, name string) ([]byte, error)
	// List returns the names of all objects under prefix, sorted.
	List(ctx context.Context, prefix string) ([]string, error)
}

var validName = regexp.MustCompile(`^[a-z0-9]+(/[a-z0-9]+)*$`)

// CheckName reports whether name is a valid object name: lowercase letters
// and digits in slash-separated parts, at most 200 bytes.
func CheckName(name string) error {
	if len(name) > 200 || !validName.MatchString(name) {
		return fmt.Errorf("invalid object name %q", name)
	}
	return nil
}

// checkPrefix allows "" or a valid name optionally ending in "/".
func checkPrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	return CheckName(strings.TrimSuffix(prefix, "/"))
}

// Open returns the store named by a URL: file:///path, s3://bucket/prefix,
// or http(s)://host/ for a sesh server (see Remote). An s3 store takes its
// credentials and endpoint from s3c.
func Open(raw string, s3c S3Config) (Store, error) {
	u, err := url.Parse(raw)
	if err != nil {
		// Its own message has the whole URL, which can hold a password.
		if ue := (*url.Error)(nil); errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("store URL: %w", err)
	}
	switch u.Scheme {
	case "file":
		// file://~/sesh names a host, ~, and what follows a # or ? isn't part
		// of the path: refused, rather than using some other folder.
		if u.Path == "" || u.Host != "" && u.Host != "localhost" || u.RawQuery != "" || u.Fragment != "" {
			return nil, errors.New("a file store URL needs a full path, like file:///var/sesh, with %23 for a # and %3F for a ?")
		}
		return &Dir{Root: filePath(u.Path)}, nil
	case "s3":
		if u.Host == "" {
			return nil, errors.New("s3 store URL needs a bucket, like s3://my-bucket/prefix")
		}
		return NewS3(u.Host, strings.Trim(u.Path, "/"), s3c)
	case "http", "https":
		return NewRemote(raw)
	default:
		return nil, fmt.Errorf("unsupported store %q: use file:///path, s3://bucket/prefix or https://host", Redact(raw))
	}
}

// Redact returns a store's URL for showing, without its user information,
// which can hold a password.
func Redact(raw string) string {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return raw
	}
	host, _, _ := strings.Cut(rest, "/")
	if i := strings.LastIndexByte(host, '@'); i >= 0 {
		return scheme + "://…" + rest[i:]
	}
	return raw
}

// FileURL returns the URL of a store in the folder dir, a full path.
func FileURL(dir string) string {
	p := filepath.ToSlash(dir)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // C:/Users/me on Windows, in a URL /C:/Users/me
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

// filePath returns the folder that a file URL's path names.
func filePath(p string) string {
	if q := strings.TrimPrefix(p, "/"); filepath.VolumeName(q) != "" {
		p = q
	}
	return filepath.FromSlash(p)
}

// Dir is a store in a local directory.
type Dir struct{ Root string }

func (d *Dir) path(name string) (string, error) {
	if err := CheckName(name); err != nil {
		return "", err
	}
	return filepath.Join(d.Root, filepath.FromSlash(name)), nil
}

// Put writes atomically: a reader sees the old object or the new one, never
// a partial one, even after a crash.
func (d *Dir) Put(_ context.Context, name string, data []byte) error {
	p, err := d.path(name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

func (d *Dir) Get(_ context.Context, name string) ([]byte, error) {
	p, err := d.path(name)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return data, err
}

func (d *Dir) List(_ context.Context, prefix string) ([]string, error) {
	if err := checkPrefix(prefix); err != nil {
		return nil, err
	}
	var names []string
	// Only the folder that the prefix names: what else is in the store's can
	// be unreadable, such as lost+found on a disk of its own. Unlike
	// filepath.WalkDir, this follows a root that is a symbolic link.
	dir := path.Clean(prefix[:strings.LastIndexByte(prefix, '/')+1])
	err := fs.WalkDir(os.DirFS(d.Root), dir, func(name string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			return nil
		}
		if strings.HasPrefix(name, prefix) && CheckName(name) == nil {
			names = append(names, name)
		}
		return nil
	})
	sort.Strings(names)
	return names, err
}
