// Gosum-audit checks every line of a go.sum file against the Go checksum database.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

func main() {
	cache := flag.String("cache", "", "where to keep answers of the checksum database (default: gosum-audit in the user's cache folder)")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: gosum-audit [-cache folder] [go.sum ...]")
		flag.PrintDefaults()
	}
	flag.Parse()
	files := flag.Args()
	if len(files) == 0 {
		files = []string{"go.sum"}
	}
	private, host, err := settings()
	if err == nil && *cache == "" {
		*cache, err = os.UserCacheDir()
		*cache = filepath.Join(*cache, "gosum-audit")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gosum-audit:", err)
		os.Exit(2)
	}
	db := &database{url: "https://" + host, keys: sumGolangOrgKeys, cache: *cache, pause: time.Second}
	os.Exit(run(db, private, files, os.Stdout, os.Stderr))
}

// settings asks the go command, because "go env -w" keeps settings outside the environment, and a private
// module's name must not be sent to a public server.
func settings() (private, host string, err error) {
	cmd := exec.Command("go", "env", "GOPRIVATE", "GONOSUMDB", "GOSUMDB")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return "", "", fmt.Errorf("could not read the Go settings: %v", err)
	}
	return parseSettings(string(out))
}

func parseSettings(out string) (private, host string, err error) {
	f := strings.Split(strings.ReplaceAll(out, "\r", ""), "\n")
	if len(f) < 3 || f[2] != "sum.golang.org" && f[2] != "sum.golang.google.cn" { // two addresses of one database
		return "", "", fmt.Errorf("the Go settings are %q, and this tool only knows GOSUMDB=sum.golang.org", f)
	}
	return f[0] + "," + f[1], f[2], nil // the go command asks about GOPRIVATE modules when GONOSUMDB leaves them out
}

func run(db *database, private string, files []string, stdout, stderr io.Writer) int {
	code := 0
	for _, file := range files {
		results, err := auditFile(db, private, file)
		if err != nil {
			fmt.Fprintf(stderr, "gosum-audit: %s: %s\n", file, plain(err.Error()))
			fmt.Fprintf(stderr, "If this keeps happening, a file in the cache may be broken: %s\n", db.cache)
			return 2
		}
		if report(stdout, file, results) {
			code = 1
		}
	}
	return code
}

// plain keeps text that may come from the server from controlling a terminal or giving GitHub Actions a command.
func plain(text string) string {
	text = strings.Map(func(r rune) rune {
		if r != '\n' && !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, strings.TrimSpace(text))
	return strings.ReplaceAll(strings.ReplaceAll(text, "##[", "## ["), "\n", "\n| ")
}

func auditFile(db *database, private, file string) ([]result, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	lines, err := parse(string(data))
	if err != nil {
		return nil, err
	}
	return audit(db, private, lines)
}

// report prints the results and says whether any of them should fail the check.
func report(w io.Writer, file string, results []result) (failed bool) {
	count := map[status]int{}
	for _, r := range results {
		count[r.status]++
		switch r.status {
		case mismatch:
			fmt.Fprintf(w, "MISMATCH %s:%d %s %s\n  go.sum:   %q\n  database: %q\n", file, r.number, r.path, r.version, r.hash, r.want)
		case missing:
			fmt.Fprintf(w, "MISSING %s:%d %s %s is not in the checksum database. If it is private, set GOPRIVATE\n", file, r.number, r.path, r.version)
		case unknown:
			fmt.Fprintf(w, "UNKNOWN %s:%d %s %s has a hash the go command ignores: %q\n", file, r.number, r.path, r.version, r.hash)
		}
	}
	fmt.Fprintf(w, "%s: %d lines, %d match, %d mismatch, %d missing, %d unknown, %d private (skipped)\n",
		file, len(results), count[match], count[mismatch], count[missing], count[unknown], count[skipped])
	return count[mismatch]+count[missing]+count[unknown] > 0
}
