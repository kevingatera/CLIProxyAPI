package auth

import (
	"testing"
	"time"
)

func TestParseCodexUsageReportReadsPlanAndWindows(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	body := []byte(`{"plan_type":"team","rate_limit":{"allowed":true,
		"primary_window":{"used_percent":"42.5","limit_window_seconds":18000,"reset_after_seconds":600},
		"secondaryWindow":{"usedPercent":7,"limitWindowSeconds":"604800","resetAt":1800086400}}}`)
	report, err := ParseCodexUsageReport(body, now)
	if err != nil {
		t.Fatal(err)
	}
	if report.PlanType != "team" || len(report.Windows) != 2 {
		t.Fatalf("report = %+v", report)
	}
	if w := report.Windows[0]; w.UsedPercent != 42.5 || w.WindowSeconds != 18000 || !w.ResetAt.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("primary = %+v", w)
	}
	if w := report.Windows[1]; w.UsedPercent != 7 || w.WindowSeconds != 604800 || !w.ResetAt.Equal(time.Unix(1800086400, 0)) {
		t.Fatalf("secondary = %+v", w)
	}
}

func TestParseCodexUsageReportWeeklyPrimaryOnly(t *testing.T) {
	body := []byte(`{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":60,"limit_window_seconds":604800,"reset_at":1800086400},"secondary_window":null}}`)
	report, err := ParseCodexUsageReport(body, time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Windows) != 1 || report.Windows[0].WindowSeconds != 604800 {
		t.Fatalf("report = %+v", report)
	}
}

func TestParseCodexUsageReportRejectsUnusablePayloads(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, body := range []string{
		`[]`,
		`{"plan_type":"team"}`,
		`{"rate_limit":{"primary_window":{"used_percent":10,"reset_at":1800086400}}}`,            // no window length
		`{"rate_limit":{"primary_window":{"limit_window_seconds":18000,"reset_at":1800086400}}}`, // no usage
		`{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000}}}`,     // no reset
	} {
		if _, err := ParseCodexUsageReport([]byte(body), now); err == nil {
			t.Fatalf("want an error for %s", body)
		}
	}
}

func TestParseCodexUsageReportStrictValues(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	valid := `{"used_percent":10,"limit_window_seconds":18000,"reset_at":1800086400}`
	for _, window := range []string{
		`{"used_percent":null,"limit_window_seconds":18000,"reset_at":1800086400}`,
		`{"used_percent":"lots","limit_window_seconds":18000,"reset_at":1800086400}`,
		`{"used_percent":true,"limit_window_seconds":18000,"reset_at":1800086400}`,
		`{"used_percent":90,"reset_at":1800086400}`,
		`{"used_percent":90,"limit_window_seconds":0,"reset_at":1800086400}`,
		`"weekly"`,
	} {
		// A malformed window fails the report even when its sibling is valid.
		body := `{"rate_limit":{"primary_window":` + valid + `,"secondary_window":` + window + `}}`
		if _, err := ParseCodexUsageReport([]byte(body), now); err == nil {
			t.Fatalf("want an error for window %s", window)
		}
	}
}

func TestParseCodexUsageReportBlockAndPlan(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	window := `"primary_window":{"used_percent":80,"limit_window_seconds":18000,"reset_at":1800086400}`
	for body, blocked := range map[string]bool{
		`{"rate_limit":{"limit_reached":true,` + window + `}}`:                 true,
		`{"rate_limit":{"allowed":false,` + window + `}}`:                      true,
		`{"rate_limit":{"allowed":"false",` + window + `}}`:                    true,
		`{"rate_limit":{"allowed":true,"limit_reached":false,` + window + `}}`: false,
		`{"rate_limit":{` + window + `}}`:                                      false,
	} {
		report, err := ParseCodexUsageReport([]byte(body), now)
		if err != nil || report.LimitReached != blocked {
			t.Fatalf("%s: report=%+v err=%v, want blocked=%v", body, report, err, blocked)
		}
	}
	report, err := ParseCodexUsageReport([]byte(`{"plan_type":{"secret":"x"},"rate_limit":{`+window+`}}`), now)
	if err != nil || report.PlanType != "" {
		t.Fatalf("non-string plan echoed: %+v %v", report, err)
	}
}

func TestParseCodexUsageReportRejectsLooseNumbers(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, body := range []string{
		`{"rate_limit":{"primary_window":{"used_percent":1e,"limit_window_seconds":18000,"reset_at":1800086400}}}`,
		`{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":0.5,"reset_at":1800086400}}}`,
		`{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":1e30,"reset_at":1800086400}}}`,
		`{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000,"reset_at":1e300}}}`,
		`{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000,"reset_after_seconds":-5}}}`,
	} {
		if _, err := ParseCodexUsageReport([]byte(body), now); err == nil {
			t.Fatalf("want an error for %s", body)
		}
	}
}
