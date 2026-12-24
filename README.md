# gosum-audit

Checks every line of a `go.sum` against the [Go checksum database](https://go.dev/ref/mod#checksum-database), and
fails when a hash is not the one the rest of the world has.

A `go.sum` in a pull request is hundreds of hashes that nobody reads. The go command compares a download with the
line in `go.sum`, and asks the checksum database only when the line is not there yet. So once a wrong hash is in the
file, nothing asks about it again. That happens when a line was written with the database turned off
(`GOSUMDB=off`, or a `GONOSUMDB` that covers too much), often behind a proxy that serves something else, or by hand.

```
$ gosum-audit
MISMATCH go.sum:5 charm.land/cvt v1.0.0
  go.sum:   "h1:AAAAwT0fV/nty77xUGJdz8oe4poWadUVgodt5Dpw+ME="
  database: ["h1:w+G3wT0fV/nty77xUGJdz8oe4poWadUVgodt5Dpw+ME="]
go.sum: 40 lines, 39 match, 1 mismatch, 0 missing, 0 unknown, 0 private (skipped)
```

## Use it

```
go install github.com/Urthella/gosum-audit@latest
gosum-audit                      # go.sum in this folder
gosum-audit go.sum go.work.sum   # or the files you name
```

It needs Go 1.27 or newer, and the go command on the PATH to read your settings.

As a GitHub Action, in a job that has Go (GitHub's own runners do):

```yaml
- uses: actions/checkout@v7
- uses: Urthella/gosum-audit@main
  env:
    GOPRIVATE: github.com/your-org/*   # only if you have private modules
  with:
    files: |
      go.sum
      tools/go.sum
```

It keeps the cache with `actions/cache` after each run that passes.

| Result | Meaning | Fails |
|---|---|---|
| match | the database has this hash | no |
| mismatch | the database has another hash | **yes** |
| missing | the database does not have this module version, or not this hash of it | **yes** |
| unknown | a hash the go command ignores: not `h1:`, or the empty `go.mod` that an old Go bug wrote. `go mod tidy` removes it | **yes** |
| private | the module matches `GOPRIVATE` or `GONOSUMDB`, and its name is not sent. Go's own toolchains are always checked | no |

Exit codes: 0 every line matches or is private, 1 some line fails, 2 it could not tell: the file is broken, the
database could not be reached, or its answer did not check out.

**Set `GOPRIVATE` before you run it on a project with private modules**, as you would for the go command. The
name of every other module is sent to sum.golang.org.

## How far it trusts the database

Not on its word. Each hash it gives is checked with Go's own client,
[golang.org/x/mod/sumdb](https://pkg.go.dev/golang.org/x/mod/sumdb): the signatures on the tree, the proof that the
record is in it, and that the tree only grew since the last run. The keys are the two built into the go command:
Ed25519 and, against quantum computers, ML-DSA-44. As in Go 1.27.5, both signatures must be there.

"Missing" is the exception: the database answers 404, and nothing signs that.

Answers are kept in your user cache folder (`-cache` names another one), and are checked again when they are read.
The newest signed tree is kept there too, so a database that later shows a different history is caught. If a file there
breaks, the tool stops with exit code 2 and names the folder: delete it.

## On real files

Checked on 2026-12-24, on one laptop. All lines matched.

| Project | Lines | First run | With the cache |
|---|---|---|---|
| kubernetes | 497 | 6 s | |
| cli/cli | 611 | 11 s | |
| prometheus | 787 | 7 s | 0.3 s |

## Prior work

- [gosumcheck](https://pkg.go.dev/golang.org/x/mod/gosumcheck), from the Go team, does the same comparison with the
  same client. It calls itself a proof of concept that should not be used in CI: it keeps nothing between runs, so it
  cannot notice a rewritten history, and it sets no exit status. Those are the parts this tool adds.
- `go mod verify` compares the module cache on your disk with `go.sum`. It does not ask whether `go.sum` is right.
- [govulncheck](https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck) looks for known vulnerabilities. A module can
  have the right hash and still be vulnerable, or malicious.

## Limits

- A match means that you have the same bytes as everyone else. It does not mean they are safe.
- Only sum.golang.org, or its other address sum.golang.google.cn. With another `GOSUMDB`, or `off`, it stops with exit code 2.
- It does not look for modules that are missing from `go.sum`. `go mod tidy -diff` does.
- Two runs at the same moment with one cache folder can keep the older of two trees.

## License

MIT
