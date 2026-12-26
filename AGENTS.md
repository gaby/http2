# Project instructions

- Always run the full test suite with the race detector: `go test -race ./...`.
- Always run modernize: `go run golang.org/x/tools/go/analysis/passes/modernize/cmd/modernize@latest -fix -test=false ./...`
- Report test results in the final summary, including the `-race` invocation.
- Once tests pass once, run the tests at least 10-20 times to detect timing issues.
