package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	venueexecution "github.com/hmlax/muskdeer/execution/venue"
)

const approval = `{"request_id":"legacy-grid-reset-test-0001","instance_id":40,"instance_key":"grid-long-ethusdt-20001","revision":1,"control_version":12,` +
	`"user_id":7,"fund_id":8,"symbol":"ETHUSDT","next_sequence":8,"stop_action_id":15,"stop_client_id":"deer_example","stop_order_id":"",` +
	`"lots":[{"sequence":6,"quantity":"0.047","entry_price":"2097.87"}]}`

func write(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "approval.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadReadsReviewedApproval(t *testing.T) {
	approved, err := load(write(t, `{"resets":[`+approval+`]}`))
	if err != nil {
		t.Fatal(err)
	}
	reset := approved.Resets[0]
	if reset.InstanceID != 40 || reset.StopOrderID != "" || len(reset.Lots) != 1 || reset.Lots[0].Quantity != "0.047" || reset.Lots[0].EntryPrice != "2097.87" {
		t.Fatalf("approval = %+v", reset)
	}
}

func TestLoadRejectsAmbiguousApprovals(t *testing.T) {
	other := strings.Replace(approval, `"instance_id":40`, `"instance_id":39`, 1)
	cases := map[string]string{
		"empty":           `{"resets":[]}`,
		"duplicate":       `{"resets":[` + approval + `,` + approval + `]}`,
		"unknown field":   `{"resets":[` + strings.Replace(approval, `"revision":1`, `"revision":1,"force":true`, 1) + `]}`,
		"trailing value":  `{"resets":[` + approval + `]}{}`,
		"numeric decimal": `{"resets":[` + strings.Replace(approval, `"quantity":"0.047"`, `"quantity":0.047`, 1) + `]}`,
		"too many":        `{"resets":[` + strings.Repeat(other+`,`, maximumResets) + approval + `]}`,
		"oversize":        `{"resets":[` + approval + `]}` + strings.Repeat(" ", maximumManifestBytes),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := load(write(t, body)); err == nil {
				t.Fatal("ambiguous approval accepted")
			}
		})
	}
}

func TestFailureNamesStageAndClassWithoutErrorText(t *testing.T) {
	err := at("venue_check", errors.Join(venueexecution.ErrLegacyGridVenue, errors.New("secret-host:1234")))
	var failed *stageError
	if !errors.As(err, &failed) || failed.stage != "venue_check" || errorClass(err) != "legacy_grid_venue" {
		t.Fatalf("stage/class = %v %q", failed, errorClass(err))
	}
	if _, err := load(filepath.Join(t.TempDir(), "missing.json")); errorClass(at("manifest", err)) != "not_found" {
		t.Fatalf("missing manifest class = %q", errorClass(err))
	}
	if errorClass(errors.New("secret-host:1234")) != "other" || at("x", nil) != nil {
		t.Fatal("unknown errors must not leak text")
	}
}
