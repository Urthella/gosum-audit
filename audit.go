package main

import (
	"bytes"
	"context"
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
	"golang.org/x/mod/sumdb/note"
	"golang.org/x/mod/sumdb/tlog"
)

type status int

const (
	unknown status = iota // a hash that the go command ignores
	match
	mismatch // the database has another hash
	missing  // the database has no such module version
	skipped  // matches GONOSUMDB or GOPRIVATE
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
	want   []string // the database's hashes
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

// audit compares every line with the checksum database. private is a list in the form of GOPRIVATE.
func audit(db *database, private string, lines []line) ([]result, error) {
	client := sumdb.NewClient(db)

	results := make([]result, len(lines))
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	var group sync.WaitGroup
	slots := make(chan struct{}, parallel)
	for i, l := range lines {
		slots <- struct{}{}
		if ctx.Err() != nil { // one failed lookup already decides the outcome
			break
		}
		group.Go(func() {
			defer func() { <-slots }()
			var err error
			if results[i], err = compare(client, private, l); err != nil {
				stop(err)
			}
		})
	}
	group.Wait()
	if db.security != "" {
		return nil, errors.New(db.security)
	}
	return results, context.Cause(ctx)
}

func compare(client *sumdb.Client, private string, l line) (result, error) {
	r := result{line: l}
	// The go command checks its own toolchains even when they match GOPRIVATE.
	if l.path != "golang.org/toolchain" && module.MatchPrefixPatterns(private, l.path) {
		r.status = skipped
		return r, nil
	}
	if !strings.HasPrefix(l.hash, "h1:") || l.hash == emptyGoModHash {
		return r, nil
	}
	found, err := client.Lookup(l.path, l.version)
	// Lookup does not wrap errors. Anything but the whole text could come from the server.
	if err != nil && err.Error() == fmt.Sprintf("%s@%s: %v", l.path, l.version, errMissing) || err == nil && len(found) == 0 {
		r.status = missing
		return r, nil
	}
	if err != nil {
		return r, err
	}
	for _, text := range found {
		r.want = append(r.want, strings.Fields(text)[2])
	}
	r.status = mismatch
	if slices.Contains(r.want, l.hash) {
		r.status = match
	}
	return r, nil
}

var errMissing = errors.New("not in the checksum database")

// database is what the sumdb client needs to talk to one checksum database.
type database struct {
	url   string
	keys  []string      // every answer must be signed with all of them
	cache string        // a folder
	pause time.Duration // before the first retry

	mu       sync.Mutex
	security string
}

// The go command has these built in, and needs both signatures: https://go.dev/src/cmd/go/internal/modfetch/key.go
var sumGolangOrgKeys = []string{
	"sum.golang.org+033de0ae+Ac4zctda0e5eza+HJyk9SxEdh+s3Ux18htTTAD8OuAn8",
	// ML-DSA-44, against quantum computers. Required by Go since 1.26.12 and 1.27.5.
	"sum.golang.org+c987407f+BjyK38Wvx91l/CPqPVRHgDgf+rabx7zGT36P7NdCmNXM6+rCZk6v9WdNxHntHWHwZAB5lDBTv3uxgOl8mpeDbKX/VXY991yo62slcnoNhfjIR6gT5oxK2KxOwZMDeLPhvh+G0Ny8ehSKrRvZYZ2XNZUvEUmN/jU++vV+/Ts035az2yRTt4s0Io1LKK+tvfQ22T6734wPEDrV1ZcPwQv9kADPjQn/FxUowpn3OMdmQP0IG0rfhZEXCoG84/xd0ayEOl8nldLxfLsPxXbN2QbRKRiDj4A44F+BuaoxAd8WHtt51U7ilFG5QMn23Vgmx2DBnG47TWo2RRCdpWax88SQEmMYJHP1t7n7ktqBNWstR3G90hYoVYuX9cxOcjy+p2aUHTtCAvQ+MKGJX3q5eOnHipOfI7sLCI8IC3QeTwVld5nXqXe/6OH+txkT1OASnZuHQHI81J8HresXzyszoINLcRDPFRUpan9Q1hZFpn0luDhA1x2jmby5Y7Gl7wHM/xACBy3GRI2XRwJQhnaEOLJS6cuAp4SYyjyK835rlHMqfJOx6qm/Qy2TBhaDiyS9r+JH3nKb+xVVn6rGL+38XN7uNVPnjQMKcwv3d5uNuRtuozRUTeEQ1DvVJn18iT6tq8pae6CIQCbu2aIinDD5WaKylu7hy4DZDzZEhZwzzliTsNL2tIdApwTwF/k2D6/Q1KvV/xdxBkMn+Q8vTbX9ls30vdDrqnGDpdlxVY3dNJBNsVzA5PrpSlaSnNBlxS8ZXM1xJA+HYzqHXxY6rVxL3Sd4A83htY3vAPF00JdFqvI7NUMmAyoIE0Bpa0rWlcoW/6+AO30z0B3GGnAMiz/j99ZdfD6bOktFDs+ARSqI22hFe7kUR7lpjYe7dGV/0LlOBODY6d+8zQ/4c1PujCsngXPteB2iyxWiBzcpFIXl+MRSPUC4QWLMuiyz6+6h5ldC0Ojkfoi+Xrrdnywjmfc3IxWVxIioOl6EepIJ8Eu/y4YL2Bw4VlFiJCMeMOboBEQbkf2VI90K+u8CC6KHwg4QPIa3HSChFtvQJemiT9RyiR6bXJLNtY15HhSLsxLCxwgvtcUP5U7i5xiM+f4SrXykb7fCbCKOu9BidtYHsiDKfu6xKnopDSpCP4qv+eo38lfyJx1hqXhwH3Wlp+GAX2tTkFlhcIkhRSwrMN86OFuRMsMhPLVGuVNJM8knVMmIDKrneM5J05H4gCzzFGKg9ybW+3sZGLHw4bCphv4qI+QxE3OqQ7jhtmor4mZi2RVerllNHbGkqeBXUuEYry+ibkhyGT6+VnF11+EIiFq0KJK7JuDQOC/916vHbLQrSAQOG5eci5sb+tUodS3ISLnKCYMVzPbjRYfU2f1N0XrWZGsxb4UXeAm7YVBQMvXiJQY7krMXFURBc+6KuN4/VBNjgjZIj+XhG78EjKni4wLiAn1SGV0AQQyhSrjjkSRu8C3tLmxRKmsqyepm/GAQdAGO6+M43eER2JwDgGQLXGUdF3WZ/ziBkIaTGE2mp84yXdeFjqArBQ8TPtdwwCHyvpx7MuFd2IZRx1K/oFX9JwWOkcE1N7V3tXpKZKwcar715OdvGYKDQlcqz7uZRgjU+LRv4FqEjTmRccsYX52nkhYNXHOYyAdODq1SkFErCYwIpf+HxaJRWDG/ovO8nUnYB6umC/vnJ4KUoFRxFtflXquGP6EwsEQAamWlWXsgvd3vsEkpT7UB+N4TGfL9Z7yLydgU2LaKunwRAtA=",
}

// An old bug wrote this hash of an empty go.mod file. The go command drops such lines.
const emptyGoModHash = "h1:G7mAYYxgmS0lVkHyy2hEOLQCFB0DlQFTMLWggykrydY="

var web = http.Client{Timeout: 30 * time.Second}

func (db *database) ReadRemote(path string) ([]byte, error) {
	var err error
	for try := range 3 {
		time.Sleep(time.Duration(try) * db.pause)
		var data []byte
		var again bool
		data, again, err = db.get(path)
		if err == nil && strings.HasPrefix(path, "/lookup/") {
			return data, db.checkAnswer(data)
		}
		if err == nil || !again {
			return data, err
		}
	}
	return nil, err
}

func (db *database) get(path string) (data []byte, again bool, err error) {
	resp, err := web.Get(db.url + path)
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
	case strings.HasPrefix(path, "/lookup/") && (code == http.StatusNotFound || code == http.StatusGone):
		return nil, false, errMissing
	default:
		return nil, code == http.StatusTooManyRequests || code >= 500, fmt.Errorf("%s%s: %s", db.url, path, resp.Status)
	}
}

// checkAnswer looks at the signatures of a lookup's answer. The client itself knows only one key.
func (db *database) checkAnswer(data []byte) error {
	_, _, tree, err := tlog.ParseRecord(data)
	if err != nil {
		return err
	}
	return db.checkTree(tree)
}

func (db *database) checkTree(tree []byte) error {
	for _, key := range db.keys {
		verifier, err := note.NewVerifier(key)
		if err != nil {
			return err
		}
		if _, err := note.Open(tree, note.VerifierList(verifier)); err != nil {
			return fmt.Errorf("key %08x: %v", verifier.KeyHash(), err)
		}
	}
	return nil
}

func (db *database) ReadConfig(file string) ([]byte, error) {
	if file == "key" {
		return []byte(db.keys[0]), nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	data, err := db.read(file)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	return data, db.checkTree(data)
}

// WriteConfig keeps the newest signed tree, so that a database that later shows another history is caught.
// shortcut: no lock between processes. Two runs at once can keep the older tree; lock the file if that matters.
func (db *database) WriteConfig(file string, old, new []byte) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	now, err := db.read(file)
	if err != nil {
		return err
	}
	if !bytes.Equal(old, now) {
		return sumdb.ErrWriteConflict
	}
	return db.write(file, new)
}

// The client checks what comes from the cache just as it checks what comes from the server.
func (db *database) ReadCache(file string) ([]byte, error) {
	data, err := os.ReadFile(db.file(file))
	if err == nil && strings.Contains(file, "/lookup/") {
		err = db.checkAnswer(data)
	}
	return data, err
}

func (db *database) WriteCache(file string, data []byte) {
	db.write(file, data) // without a cache the next run is slower, not wrong
}

func (db *database) file(name string) string {
	return filepath.Join(db.cache, filepath.FromSlash(name))
}

// read gives nothing for a file that does not exist.
func (db *database) read(name string) (data []byte, err error) {
	err = patiently(func() error {
		data, err = os.ReadFile(db.file(name))
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// patiently tries again, because Windows refuses a file for a moment while another run replaces it.
func patiently(use func() error) (err error) {
	for range 50 {
		if err = use(); err == nil || errors.Is(err, fs.ErrNotExist) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return err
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
		err = patiently(func() error { return os.Rename(temp.Name(), file) })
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
