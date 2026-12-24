package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	return &database{url: server.URL, key: verifier, cache: t.TempDir()}
}

func check(t *testing.T, db *database, private, gosum string) (code int, stdout, stderr string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "go.sum")
	if err := os.WriteFile(file, []byte(gosum), 0o600); err != nil {
		t.Fatal(err)
	}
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
	db := serve(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { sent.Add(1); next.ServeHTTP(w, r) })
	})
	check(t, db, "corp.example", "corp.example/secret v1.0.0 "+good+"\n")
	if sent.Load() != 0 {
		t.Errorf("%d requests for a private module", sent.Load())
	}
}

func TestSeveralFiles(t *testing.T) {
	dir := t.TempDir()
	ok, bad := filepath.Join(dir, "a.sum"), filepath.Join(dir, "b.sum")
	os.WriteFile(ok, []byte("example.com/a v1.0.0 "+good+"\n"), 0o600)
	os.WriteFile(bad, []byte("example.com/a v1.0.0 "+other+"\n"), 0o600)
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
	stranger.key = serve(t, nil).key

	for _, c := range []struct {
		name  string
		db    *database
		gosum string
		want  string
	}{
		{"the server is down", serve(t, always(http.StatusBadGateway)), line, "502"},
		{"the server refuses", serve(t, always(http.StatusForbidden)), line, "403"},
		{"another key signed the answers", stranger, line, "note"},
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
	db := serve(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { sent.Add(1); next.ServeHTTP(w, r) })
	})
	const gosum = "example.com/a v1.0.0 " + good + "\nexample.com/b v1.0.0 " + good + "\n"
	check(t, db, "", gosum)
	first := sent.Swap(0)
	if code, out, errs := check(t, db, "", gosum); code != 0 || first == 0 || sent.Load() != 0 {
		t.Errorf("exit %d, %d requests, then %d\n%s%s", code, first, sent.Load(), out, errs)
	}
	// The cache is not trusted: a changed hash in it is an error, not a mismatch to blame on go.sum.
	files, _ := filepath.Glob(filepath.Join(db.cache, "sum.test", "lookup", "example.com", "a@*"))
	if len(files) != 1 {
		t.Fatal(files)
	}
	data, _ := os.ReadFile(files[0])
	os.WriteFile(files[0], bytes.ReplaceAll(data, []byte(good), []byte(other)), 0o600)
	if code, out, _ := check(t, db, "", "example.com/a v1.0.0 "+other+"\n"); code != 2 {
		t.Errorf("a changed cache: exit %d\n%s", code, out)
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

func replace(next http.Handler, old, new string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := httptest.NewRecorder()
		next.ServeHTTP(answer, r)
		w.WriteHeader(answer.Code)
		w.Write(bytes.ReplaceAll(answer.Body.Bytes(), []byte(old), []byte(new)))
	})
}
