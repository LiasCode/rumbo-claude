package claude

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"rumbo-claude/protocol"
)

// The usage function asks for the subscription's limits with the stored
// sign-in and says each one, with when it resets.
func TestUsageShowsEachLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/"+usagePath || r.Header.Get("Authorization") != "Bearer test-access" {
			t.Errorf("request: %s %s", r.Method, r.URL.Path)
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"five_hour":{"utilization":7.0,"resets_at":"2099-01-01T00:00:00Z"},"limits":[
			{"kind":"session","percent":7,"severity":"normal","resets_at":"2099-01-01T00:00:00Z","scope":null},
			{"kind":"weekly_scoped","percent":96,"severity":"warning","resets_at":"2099-01-03T00:00:00Z","scope":{"model":{"display_name":"Opus"}}}
		]}`)
	}))

	defer server.Close()

	handler := testHandler(t)
	handler.apiURL = server.URL

	if _, err := handler.Initialize(context.Background(), protocol.InitializeParams{}); err != nil {
		t.Fatal(err)
	}

	result, err := handler.InvokeDialog(context.Background(), "usage", nil, nil)
	text, _ := result.(string)

	if err != nil || !strings.Contains(text, "- Session (5 hours): 7% used, resets ") || !strings.Contains(text, "- Weekly, Opus: 96% used (warning), resets ") {
		t.Fatalf("usage = %q, %v", text, err)
	}

	if strings.Count(text, "\n- ") != 2 || strings.Contains(text, "test-access") {
		t.Fatalf("usage = %q", text)
	}
}

// Without the list of limits, the older five-hour and seven-day windows are
// read; reset times are relative to now.
func TestDescribeUsageReadsTheOlderWindows(t *testing.T) {
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	answer := subscriptionUsage{
		FiveHour: &usageWindow{Utilization: 12, ResetsAt: "2026-12-05T18:30:00Z"},
		SevenDay: &usageWindow{Utilization: 40.4, ResetsAt: "not a time"},
	}

	text := describeUsage(answer, now)

	if !strings.Contains(text, "- Session (5 hours): 12% used, resets ") || !strings.Contains(text, "(in 2h30m)") || !strings.Contains(text, "- Weekly, all models: 40% used\n") {
		t.Fatalf("usage = %q", text)
	}

	if text := describeUsage(subscriptionUsage{}, now); !strings.Contains(text, "no limits") {
		t.Fatalf("empty usage = %q", text)
	}
}
