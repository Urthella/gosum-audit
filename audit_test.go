package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/mod/sumdb"
	"golang.org/x/mod/sumdb/note"
)

const (
	good  = "h1:w+G3wT0fV/nty77xUGJdz8oe4poWadUVgodt5Dpw+ME="
	other = "h1:AAAAwT0fV/nty77xUGJdz8oe4poWadUVgodt5Dpw+ME="
)

// serve starts a checksum database that knows every version of example.com modules, with the hash "good".
// It speaks the real protocol: signed trees, tiles and records.
func serve(t *testing.T, wrap func(http.Handler) http.Handler) *database {
	t.Helper()
	signer, verifier, err := note.GenerateKey(rand.Reader, "sum.test")
	if err != nil {
		t.Fatal(err)
	}
	return serveAs(t, signer, verifier, wrap)
}

func serveAs(t *testing.T, signer, verifier string, wrap func(http.Handler) http.Handler) *database {
	t.Helper()
	var handler http.Handler = sumdb.NewServer(sumdb.NewTestServer(signer, func(path, version string) ([]byte, error) {
		if !strings.HasPrefix(path, "example.com/") {
			return nil, os.ErrNotExist
		}
		if path == "example.com/only-go.mod" {
			return []byte(path + " " + version + "/go.mod " + good + "\n"), nil
		}
		return []byte(path + " " + version + " " + good + "\n" + path + " " + version + "/go.mod " + good + "\n"), nil
	}))
	if wrap != nil {
		handler = wrap(handler)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &database{url: server.URL, keys: []string{verifier}, cache: t.TempDir()}
}

func check(t *testing.T, db *database, private, gosum string) (code int, stdout, stderr string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "go.sum")
	write(t, file, gosum)
	var out, errs bytes.Buffer
	code = run(db, private, []string{file}, &out, &errs)
	return code, out.String(), errs.String()
}

func TestRun(t *testing.T) {
	for _, c := range []struct {
		name, private, gosum string
		code                 int
		want                 string
	}{
		{"all lines match", "", "example.com/a v1.0.0 " + good + "\nexample.com/a v1.0.0/go.mod " + good + "\n", 0, "2 lines, 2 match, 0 mismatch"},
		{"empty file", "", "", 0, "0 lines"},
		{"a changed module hash", "", "example.com/a v1.0.0 " + other + "\n", 1, ":1 example.com/a v1.0.0\n"},
		{"a changed go.mod hash", "", "\nexample.com/a v1.0.0 " + good + "\nexample.com/a v1.0.0/go.mod " + other + "\n", 1, ":3 example.com/a v1.0.0/go.mod\n"},
		{"a second, wrong hash for one version", "", "example.com/a v1.0.0 " + good + "\nexample.com/a v1.0.0 " + other + "\n", 1, "1 match, 1 mismatch"},
		{"a module the database does not know", "", "corp.example/x v1.0.0 " + good + "\n", 1, "1 missing"},
		{"a hash the database does not have", "", "example.com/only-go.mod v1.0.0 " + good + "\n", 1, "1 missing"},
		{"a private module", "corp.example/*", "corp.example/x v1.0.0 " + good + "\nexample.com/a v1.0.0 " + good + "\n", 0, "1 match, 0 mismatch, 0 missing, 0 unknown, 1 private"},
		{"a hash of an unknown kind", "", "example.com/a v1.0.0 h2:abc\n", 1, `ignores: "h2:abc"`},
		{"a private module with a hash of an unknown kind", "corp.example", "corp.example/x v1.0.0 h2:abc\n", 0, "1 private"},
		{"the hash of an empty go.mod", "", "example.com/a v1.0.0/go.mod h1:G7mAYYxgmS0lVkHyy2hEOLQCFB0DlQFTMLWggykrydY=\n", 1, "1 unknown"},
		{"a Go toolchain is never private", "golang.org", "golang.org/toolchain v0.0.1-go1.99.0.linux-amd64 " + good + "\n", 1, "1 missing"},
		{"an upper-case path", "", "example.com/BurntSushi/toml v1.0.0 " + good + "\n", 0, "1 match"},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, out, errs := check(t, serve(t, nil), c.private, c.gosum)
			if code != c.code || !strings.Contains(out, c.want) {
				t.Errorf("exit %d, want %d with %q\n%s%s", code, c.code, c.want, out, errs)
			}
		})
	}
}

func TestMismatchShowsBothHashes(t *testing.T) {
	_, out, _ := check(t, serve(t, nil), "", "example.com/a v1.0.0 "+other+"\n")
	if !strings.Contains(out, "go.sum:   \""+other) || !strings.Contains(out, "database: [\""+good) {
		t.Error(out)
	}
}

func TestPrivateNamesAreNotSent(t *testing.T) {
	var sent atomic.Int32
	db := serve(t, count(&sent))
	if code, out, errs := check(t, db, "corp.example", "corp.example/secret v1.0.0 "+good+"\n"); code != 0 {
		t.Errorf("exit %d\n%s%s", code, out, errs)
	}
	if sent.Load() != 0 {
		t.Errorf("%d requests for a private module", sent.Load())
	}
}

func TestSeveralFiles(t *testing.T) {
	dir := t.TempDir()
	ok, bad := filepath.Join(dir, "a.sum"), filepath.Join(dir, "b.sum")
	write(t, ok, "example.com/a v1.0.0 "+good+"\n")
	write(t, bad, "example.com/a v1.0.0 "+other+"\n")
	var out bytes.Buffer
	if code := run(serve(t, nil), "", []string{bad, ok}, &out, &out); code != 1 || !strings.Contains(out.String(), "a.sum: 1 lines, 1 match") {
		t.Errorf("exit %d\n%s", code, out.String())
	}
}

// When the tool cannot tell, it must not say that all is well, and must not call it a mismatch either.
func TestCannotTell(t *testing.T) {
	const line = "example.com/a v1.0.0 " + good + "\n"
	always := func(status int) func(http.Handler) http.Handler {
		return func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		}
	}
	stranger := serve(t, nil)
	stranger.keys = serve(t, nil).keys
	unsigned := serve(t, nil)
	unsigned.keys = append(unsigned.keys, stranger.keys...)

	for _, c := range []struct {
		name  string
		db    *database
		gosum string
		want  string
	}{
		{"the server is down", serve(t, always(http.StatusBadGateway)), line, "502 Bad Gateway"},
		{"the server refuses", serve(t, always(http.StatusForbidden)), line, "403 Forbidden"},
		{"the proof is not there", serve(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/tile/") {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				next.ServeHTTP(w, r)
			})
		}), line, "404 Not Found"},
		{"another key signed the answers", stranger, line, "note"},
		{"one of the two signatures is not there", unsigned, line, "no verifiable signatures"},
		{"an error that says it is missing", serve(t, func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err == nil {
					fmt.Fprint(conn, "HTTP/1.1 403 not in the checksum database\r\nContent-Length: 0\r\n\r\n")
					conn.Close()
				}
			})
		}), line, "403 not in"},
		{"the hash in the answer was changed", serve(t, func(next http.Handler) http.Handler { return replace(next, good, other) }), line, "authenticate"},
		{"too few fields", serve(t, nil), "example.com/a v1.0.0\n", "line 1 has 2 fields"},
		{"too many fields", serve(t, nil), "example.com/a v1.0.0 " + good + " x\n", "line 1 has 4 fields"},
		{"a merge conflict", serve(t, nil), line + "<<<<<<< HEAD\n", "line 2 has 2 fields"},
		{"a bad path", serve(t, nil), "example.com/\x1b[2J v1.0.0 " + good + "\n", "line 1: malformed module path"},
		{"a bad version", serve(t, nil), "example.com/a latest " + good + "\n", `"latest" is not a version`},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, out, errs := check(t, c.db, "", c.gosum)
			if code != 2 || !strings.Contains(errs, c.want) || out != "" {
				t.Errorf("exit %d, want 2 with %q\n%s%s", code, c.want, out, errs)
			}
		})
	}
}

func TestOutageStopsEarly(t *testing.T) {
	var sent atomic.Int32
	db := serve(t, func(http.Handler) http.Handler {
		return count(&sent)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	})
	var gosum strings.Builder
	for i := range 500 {
		fmt.Fprintf(&gosum, "example.com/m%d v1.0.0 %s\n", i, good)
	}
	code, _, errs := check(t, db, "", gosum.String())
	if code != 2 || sent.Load() > 100 || strings.Count(errs, "\n") != 2 {
		t.Errorf("exit %d after %d requests\n%s", code, sent.Load(), errs)
	}
}

func TestParseSettings(t *testing.T) {
	for _, c := range []struct{ out, private, host string }{
		{"\n\nsum.golang.org\n", ",", "sum.golang.org"},
		{"corp.example/*\r\nexample.org\r\nsum.golang.google.cn\r\n", "corp.example/*,example.org", "sum.golang.google.cn"},
		{"\n\noff\n", "", ""},
		{"\n\nsum.golang.org https://proxy.example\n", "", ""},
		{"", "", ""},
	} {
		private, host, err := parseSettings(c.out)
		if private != c.private || host != c.host || (err == nil) != (c.host != "") {
			t.Errorf("%q: %q, %q, %v", c.out, private, host, err)
		}
	}
}

// testdata/latest is what sum.golang.org answered on 2026-12-24. It is signed with both of Go's keys.
func TestRealSignatures(t *testing.T) {
	tree, err := os.ReadFile("testdata/latest")
	if err != nil {
		t.Fatal(err)
	}
	db := &database{keys: sumGolangOrgKeys}
	if err := db.checkTree(tree); err != nil {
		t.Error(err)
	}
	lines := strings.SplitAfter(string(tree), "\n")
	for _, i := range []int{4, 5} {
		if err := db.checkTree([]byte(strings.Join(slices.Delete(slices.Clone(lines), i, i+1), ""))); err == nil {
			t.Errorf("accepted without line %d: %q", i+1, lines[i])
		}
	}
}

func TestServerTextIsPlain(t *testing.T) {
	if got, want := plain("a\x1b[2J\n::error::b ##[add-mask]c\r\n"), "a?[2J\n| ::error::b ## [add-mask]c"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Several jobs on one machine can share the cache folder.
func TestRunsAtTheSameTime(t *testing.T) {
	db := serve(t, nil)
	var group sync.WaitGroup
	for run := range 8 {
		group.Go(func() {
			for i := range 10 {
				one := &database{url: db.url, keys: db.keys, cache: db.cache}
				if _, err := audit(one, "", []line{{1, fmt.Sprintf("example.com/m%d-%d", run, i), "v1.0.0", good}}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	group.Wait()
}

func TestMissingFile(t *testing.T) {
	var out bytes.Buffer
	if code := run(serve(t, nil), "", []string{filepath.Join(t.TempDir(), "go.sum")}, &out, &out); code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
}

func TestRetries(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusTooManyRequests} {
		var failed atomic.Int32
		db := serve(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/lookup/") && failed.Add(1) <= 2 {
					w.WriteHeader(status)
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		if code, out, errs := check(t, db, "", "example.com/a v1.0.0 "+good+"\n"); code != 0 {
			t.Errorf("after two %d answers: exit %d\n%s%s", status, code, out, errs)
		}
	}
}

func TestWriteConfigConflict(t *testing.T) {
	db := &database{cache: t.TempDir()}
	if err := db.WriteConfig("", nil, []byte("two")); err == nil {
		t.Fatal("a folder was overwritten")
	}
	if err := db.WriteConfig("latest", nil, []byte("two")); err != nil {
		t.Fatal(err)
	}
	if err := db.WriteConfig("latest", []byte("one"), []byte("three")); !errors.Is(err, sumdb.ErrWriteConflict) {
		t.Errorf("got %v", err)
	}
}

func TestSecondRunUsesTheCache(t *testing.T) {
	var sent atomic.Int32
	db := serve(t, count(&sent))
	const gosum = "example.com/a v1.0.0 " + good + "\nexample.com/b v1.0.0 " + good + "\n"
	check(t, db, "", gosum)
	first := sent.Swap(0)
	if code, out, errs := check(t, db, "", gosum); code != 0 || first == 0 || sent.Load() != 0 {
		t.Errorf("exit %d, %d requests, then %d\n%s%s", code, first, sent.Load(), out, errs)
	}
	// The cache is not trusted: a changed hash in it is an error, not a mismatch to blame on go.sum.
	files, err := filepath.Glob(filepath.Join(db.cache, "sum.test", "lookup", "example.com", "a@*"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	write(t, files[0], strings.ReplaceAll(string(data), good, other))
	if code, out, _ := check(t, db, "", "example.com/a v1.0.0 "+other+"\n"); code != 2 {
		t.Errorf("a changed cache: exit %d\n%s", code, out)
	}
}

// What an older version kept, or someone put there, needs every signature too.
func TestCacheNeedsEverySignature(t *testing.T) {
	db := serve(t, nil)
	if code, out, errs := check(t, db, "", "example.com/a v1.0.0 "+good+"\n"); code != 0 {
		t.Fatal(code, out, errs)
	}
	db.keys = append(db.keys, serve(t, nil).keys...)
	if _, err := db.ReadCache("sum.test/lookup/example.com/a@v1.0.0"); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Errorf("lookup: %v", err)
	}
	if data, err := db.ReadConfig("sum.test/latest"); err == nil {
		t.Errorf("latest: %q", data)
	}
}

// A database that signs two different histories is caught on the next run.
func TestAnotherHistoryIsCaught(t *testing.T) {
	signer, verifier, err := note.GenerateKey(rand.Reader, "sum.test")
	if err != nil {
		t.Fatal(err)
	}
	one, two := serveAs(t, signer, verifier, nil), serveAs(t, signer, verifier, nil)
	two.cache = one.cache
	if code, out, errs := check(t, one, "", "example.com/a v1.0.0 "+good+"\nexample.com/b v1.0.0 "+good+"\n"); code != 0 {
		t.Fatal(code, out, errs)
	}
	code, out, errs := check(t, two, "", "example.com/c v1.0.0 "+good+"\nexample.com/d v1.0.0 "+good+"\nexample.com/e v1.0.0 "+good+"\n")
	if code != 2 || !strings.Contains(errs, "SECURITY ERROR") {
		t.Errorf("exit %d\n%s%s", code, out, errs)
	}
}

func count(n *atomic.Int32) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1); next.ServeHTTP(w, r) })
	}
}

func write(t *testing.T, file, data string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func replace(next http.Handler, old, new string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := httptest.NewRecorder()
		next.ServeHTTP(answer, r)
		w.WriteHeader(answer.Code)
		w.Write(bytes.ReplaceAll(answer.Body.Bytes(), []byte(old), []byte(new)))
	})
}
