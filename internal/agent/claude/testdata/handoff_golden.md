# Handoff (generated from the transcript; the previous agent wrote none)

## Original task
Add a retry to the fetch helper and cover it with a test.

## Files touched
- /work/app/fetch.go
- /work/app/fetch_test.go

## Todo list (last state)
- [completed] Add retry
- [in_progress] Write test

## Last commands
- `go test ./...`
- `go test -run TestRetry ./app/`

## Last assistant notes
1. I will start by reading the helper.
2. Retry is in; the test fails on the backoff assertion.
