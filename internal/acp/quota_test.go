package acp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

const quotaResponse = `{
  "status":"SUCCESS",
  "command":{"name":"usage","data":{"groups":[
    {"name":"Gemini Models","buckets":[
      {"window":"weekly","remaining_fraction":0.8,"reset_time":"2026-11-30T12:00:00Z"},
      {"window":"5h","remaining_fraction":0},
      {"window":"credits","remaining_fraction":1},
      {"window":"weekly","disabled":true}
    ]},
    {"name":"Claude and GPT models","buckets":[
      {"window":"weekly","remaining_fraction":0,"reset_time":"2026-12-02T01:11:00Z"},
      {"window":"5h","remaining_fraction":0.01646759919822216,"disabled":true}
    ]}
  ]}}
}`

func TestParseQuota(t *testing.T) {
	quota, err := parseQuota([]byte(quotaResponse))
	if err != nil || len(quota.Groups) != 2 {
		t.Fatalf("quota = %+v, err = %v", quota, err)
	}
	group := quota.Groups[0]
	if group.Name != "Gemini Models" || len(group.Windows) != 2 {
		t.Fatalf("group = %+v", group)
	}
	weekly, fiveHours := group.Windows[0], group.Windows[1]
	if weekly.Window != "weekly" || weekly.RemainingFraction != 0.8 || weekly.ResetAt == nil || weekly.ResetAt.Day() != 30 ||
		fiveHours.Window != "5h" || fiveHours.RemainingFraction != 0 || fiveHours.ResetAt != nil {
		t.Fatalf("windows = %+v", group.Windows)
	}
	thirdParty := quota.Groups[1]
	if thirdParty.Name != "Claude and GPT models" || len(thirdParty.Windows) != 2 {
		t.Fatalf("missing reported quota windows: %+v", thirdParty)
	}
	weekly, fiveHours = thirdParty.Windows[0], thirdParty.Windows[1]
	if weekly.Disabled || weekly.RemainingFraction != 0 || weekly.ResetAt == nil ||
		fiveHours.Window != "5h" || !fiveHours.Disabled || fiveHours.RemainingFraction != 0.01646759919822216 || fiveHours.ResetAt != nil {
		t.Fatalf("disabled quota or its reset time was misreported: %+v", thirdParty.Windows)
	}
	if _, err := parseQuota([]byte(`{"status":"SUCCESS","response":"model prompt result"}`)); err == nil {
		t.Fatal("ordinary prompts must not be reported as quota")
	}
}

func TestReadQuotaChecksVersionBeforeInvokingUsage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX executable fixture")
	}
	dir := t.TempDir()
	called := filepath.Join(dir, "usage-invoked")
	t.Setenv("PUDDING_TEST_QUOTA_CALLED", called)
	for _, entry := range []struct {
		version string
		allowed bool
	}{{"1.1.10", false}, {"1.1.11", true}} {
		t.Run(entry.version, func(t *testing.T) {
			path := filepath.Join(dir, "agy")
			script := `#!/bin/sh
if [ "$1" = "--version" ]; then printf '%s\n' '` + entry.version + `'; exit 0; fi
: > "$PUDDING_TEST_QUOTA_CALLED"
if [ "$*" != '-p /usage --output-format json --settings {"disableSlashCommands":false}' ]; then exit 2; fi
cat <<'JSON'
` + quotaResponse + "\nJSON\n"
			if err := os.WriteFile(path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			quota, err := Antigravity.ReadQuota(context.Background(), []string{path})
			if entry.allowed {
				if err != nil || len(quota.Groups) != 2 {
					t.Fatalf("quota = %+v, err = %v", quota, err)
				}
			} else if !errors.Is(err, ErrQuotaCLITooOld) {
				t.Fatalf("expected a version error, got %v", err)
			}
			_, err = os.Stat(called)
			if entry.allowed && err != nil || !entry.allowed && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected /usage invocation status: %v", err)
			}
		})
	}
}

func TestQoderCreditBuckets(t *testing.T) {
	usage := qoderUsage{
		UserQuota:          qoderBucket{Remaining: new(10.0), Available: new(false)},
		AddOnQuota:         qoderBucket{Remaining: new(3.5)},
		OrgResourcePackage: qoderBucket{Remaining: new(4.0), Cap: new(100.0)},
	}
	q, err := usage.snapshot()
	if err != nil || len(q.Credits) != 2 || q.Credits[0].Kind != "addon" || q.Credits[0].Total != nil || q.Credits[0].Remaining != 3.5 ||
		q.Credits[1].Kind != "organization" || q.Credits[1].Total == nil || *q.Credits[1].Total != 100 || q.ExpiresAt != nil {
		t.Fatalf("credits = %+v, err = %v", q, err)
	}
	if _, err := (qoderUsage{}).snapshot(); err == nil {
		t.Fatal("missing account data must not look like zero balance")
	}
}
