package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/ledger"
)

func TestGetIncludesLedger(t *testing.T) {
	f := newFake()
	opt := WithLedger(func(id string) *ledger.Summary {
		if id == "a1" {
			return &ledger.Summary{Steps: 3, NextStep: "docs"}
		}
		return nil
	})
	h := NewHandler(f, nil, "v", opt)
	call(h, "POST", "/v1/jobs", okSubmit)
	var v JobView
	r := call(h, "GET", "/v1/jobs/a1", "")
	if err := json.Unmarshal([]byte(r.body), &v); err != nil || r.code != 200 || v.Ledger == nil || v.Ledger.Steps != 3 || v.Ledger.NextStep != "docs" {
		t.Fatalf("%d %s", r.code, r.body)
	}
	// The list does not carry ledgers.
	r = call(h, "GET", "/v1/jobs", "")
	if r.code != 200 || strings.Contains(r.body, `"ledger"`) {
		t.Fatalf("list: %d %s", r.code, r.body)
	}
	// Without the option the field is absent.
	r = call(NewHandler(f, nil, "v"), "GET", "/v1/jobs/a1", "")
	if strings.Contains(r.body, `"ledger"`) {
		t.Fatalf("unexpected ledger: %s", r.body)
	}
}
