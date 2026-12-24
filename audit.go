package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
	"golang.org/x/mod/sumdb"
)

type status int

const (
	match    status = iota
	mismatch        // the database has another hash
	missing         // the database has no such module version
	skipped         // matches GONOSUMDB or GOPRIVATE
	unknown         // not an h1: hash, which the go command ignores
)

// line is one line of a go.sum file.
type line struct {
	number  int
	path    string
	version string // with /go.mod when the hash is of the go.mod file only
	hash    string
}

type result struct {
	line
	status status
	want   []string // the database's hashes, on a mismatch
}

func parse(data string) ([]line, error) {
	var lines []line
	number := 0
	for text := range strings.Lines(data) {
		number++
		f := strings.Fields(text)
		if len(f) == 0 {
			continue
		}
		if len(f) != 3 {
			return nil, fmt.Errorf("line %d has %d fields instead of 3", number, len(f))
		}
		if err := module.CheckPath(f[0]); err != nil {
			return nil, fmt.Errorf("line %d: %v", number, err)
		}
		if !semver.IsValid(strings.TrimSuffix(f[1], "/go.mod")) {
			return nil, fmt.Errorf("line %d: %q is not a version", number, f[1])
		}
		lines = append(lines, line{number, f[0], f[1], f[2]})
	}
	return lines, nil
}

const parallel = 16

// audit compares every line with the checksum database. private is a list in the form of GONOSUMDB.
// The client checks each answer against the database's signature and its Merkle tree.
func audit(db *database, private string, lines []line) ([]result, error) {
	client := sumdb.NewClient(db)
	client.SetGONOSUMDB(private)

	results := make([]result, len(lines))
	errs := make([]error, len(lines))
	var group sync.WaitGroup
	slots := make(chan struct{}, parallel)
	for i, l := range lines {
		slots <- struct{}{}
		group.Go(func() {
			defer func() { <-slots }()
			results[i], errs[i] = compare(client, l)
		})
	}
	group.Wait()
	if db.security != "" {
		return nil, errors.New(db.security)
	}
	return results, errors.Join(errs...)
}

func compare(client *sumdb.Client, l line) (result, error) {
	r := result{line: l}
	if !strings.HasPrefix(l.hash, "h1:") {
		r.status = unknown
		return r, nil
	}
	found, err := client.Lookup(l.path, l.version)
	switch {
	case err == sumdb.ErrGONOSUMDB:
		r.status = skipped
	case err != nil && strings.Contains(err.Error(), errMissing.Error()): // Lookup does not wrap errors
		r.status = missing
	case err != nil:
		return r, err
	case len(found) == 0:
		r.status = missing
	default:
		for _, text := range found {
			r.want = append(r.want, strings.Fields(text)[2])
		}
		if slices.Contains(r.want, l.hash) {
			r.want = nil
		} else {
			r.status = mismatch
		}
	}
	return r, nil
}

var errMissing = errors.New("not in the checksum database")

// database is what the sumdb client needs to talk to one checksum database.
type database struct {
	url   string
	key   string
	cache string        // a folder
	pause time.Duration // before the first retry

	mu       sync.Mutex
	security string
}

var sumGolangOrg = database{
	url: "https://sum.golang.org",
	// The key the go command has built in: https://go.dev/src/cmd/go/internal/modfetch/key.go
	key:   "sum.golang.org+033de0ae+Ac4zctda0e5eza+HJyk9SxEdh+s3Ux18htTTAD8OuAn8",
	pause: time.Second,
}

var web = http.Client{Timeout: 30 * time.Second}

func (db *database) ReadRemote(path string) ([]byte, error) {
	var err error
	for try := range 3 {
		time.Sleep(time.Duration(try) * db.pause)
		var data []byte
		var again bool
		if data, again, err = get(db.url + path); err == nil || !again {
			return data, err
		}
	}
	return nil, err
}

func get(url string) (data []byte, again bool, err error) {
	resp, err := web.Get(url)
	if err != nil {
		return nil, true, err
	}
	defer resp.Body.Close()
	data, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch code := resp.StatusCode; {
	case err != nil:
		return nil, true, err
	case code == http.StatusOK:
		return data, false, nil
	case code == http.StatusNotFound || code == http.StatusGone:
		return nil, false, errMissing
	default:
		return nil, code == http.StatusTooManyRequests || code >= 500, fmt.Errorf("%s: %s", url, resp.Status)
	}
}

func (db *database) ReadConfig(file string) ([]byte, error) {
	if file == "key" {
		return []byte(db.key), nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	data, err := os.ReadFile(db.file(file))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// WriteConfig keeps the newest signed tree, so that a database that later shows another history is caught.
// shortcut: no lock between processes. Two runs at once can keep the older tree; lock the file if that matters.
func (db *database) WriteConfig(file string, old, new []byte) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	now, err := os.ReadFile(db.file(file))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if !bytes.Equal(old, now) {
		return sumdb.ErrWriteConflict
	}
	return db.write(file, new)
}

// The client checks what comes from the cache just as it checks what comes from the server.
func (db *database) ReadCache(file string) ([]byte, error) { return os.ReadFile(db.file(file)) }

func (db *database) WriteCache(file string, data []byte) {
	db.write(file, data) // without a cache the next run is slower, not wrong
}

func (db *database) file(name string) string {
	return filepath.Join(db.cache, filepath.FromSlash(name))
}

// write leaves no half-written file behind when the run is stopped.
func (db *database) write(name string, data []byte) error {
	file := db.file(name)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(file), "new-*")
	if err != nil {
		return err
	}
	_, err = temp.Write(data)
	if err = errors.Join(err, temp.Close()); err == nil {
		err = os.Rename(temp.Name(), file)
	}
	if err != nil {
		os.Remove(temp.Name())
	}
	return err
}

func (db *database) SecurityError(text string) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.security = text
}

func (db *database) Log(string) {}
