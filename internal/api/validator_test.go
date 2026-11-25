package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/job"
)

func TestSubmitValidator(t *testing.T) {
	f := newFake()
	var seen []string
	h := NewHandler(f, nil, "v", WithSubmitValidator(func(_ context.Context, sp job.RunSpec) error {
		seen = append(seen, sp.Dir)
		if strings.Contains(sp.Dir, "bad") {
			return errors.New("workdir must be owned by the job user")
		}
		return nil
	}))
	if r := call(h, "POST", "/v1/jobs", `{"id":"ok1","spec":{"dir":"/w/good","prompt":"p"}}`); r.code != 201 {
		t.Fatalf("good: %d %s", r.code, r.body)
	}
	r := call(h, "POST", "/v1/jobs", `{"id":"no1","spec":{"dir":"/w/bad","prompt":"p"}}`)
	if r.code != 400 || !strings.Contains(r.body, "workdir must be owned by the job user") {
		t.Fatalf("bad: %d %s", r.code, r.body)
	}
	if _, ok := f.specs["no1"]; ok {
		t.Fatal("a refused spec must not reach the backend")
	}
	// Invalid requests never reach the validator.
	n := len(seen)
	call(h, "POST", "/v1/jobs", `{"spec":{"dir":"relative","prompt":"p"}}`)
	call(h, "POST", "/v1/jobs", `not json`)
	if len(seen) != n {
		t.Fatalf("validator ran for an invalid request: %v", seen[n:])
	}
}

// The workdir check used to sniff the body with encoding/json before the handler
// decoded it. A body that the sniffer could not parse but the handler accepted
// (or the reverse) bypassed it. Now the validator sees exactly what the handler
// accepted, and trailing garbage is rejected by the handler itself.
func TestSubmitTrailingDataBypass(t *testing.T) {
	f := newFake()
	validated := 0
	h := NewHandler(f, nil, "v", WithSubmitValidator(func(context.Context, job.RunSpec) error {
		validated++
		return errors.New("refused")
	}))
	for name, body := range map[string]string{
		"trailing brace":   `{"id":"a","spec":{"dir":"/w/bad","prompt":"p"}}}`,
		"trailing bracket": `{"id":"a","spec":{"dir":"/w/bad","prompt":"p"}}]`,
		"second object":    `{"id":"a","spec":{"dir":"/w/bad","prompt":"p"}} {}`,
		"trailing junk":    `{"id":"a","spec":{"dir":"/w/bad","prompt":"p"}} x`,
	} {
		r := call(h, "POST", "/v1/jobs", body)
		if r.code != 400 {
			t.Errorf("%s: %d %s, want 400", name, r.code, r.body)
		}
		if _, ok := f.specs["a"]; ok {
			t.Fatalf("%s: the job reached the backend", name)
		}
	}
	// Trailing whitespace is fine and the validator then runs and refuses.
	if r := call(h, "POST", "/v1/jobs", `{"id":"a","spec":{"dir":"/w/bad","prompt":"p"}}`+" \n\n"); r.code != 400 || validated != 1 {
		t.Fatalf("whitespace: %d %s validated=%d", r.code, r.body, validated)
	}
}
