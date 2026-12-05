package claude

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// usagePath is where Claude Code asks for the subscription's limits. It is
// not part of the public API, so its answer is read loosely: what is missing
// is left out.
const usagePath = "api/oauth/usage"

// usageURL is where a person sees the same on the web.
const usageURL = "https://claude.ai/settings/usage"

// subscriptionUsage is the part of the answer this provider shows. Limits is
// the current form; FiveHour and SevenDay are the older one, read when
// Limits is absent.
type subscriptionUsage struct {
	Limits []struct {
		Kind     string  `json:"kind"`
		Percent  float64 `json:"percent"`
		Severity string  `json:"severity"`
		ResetsAt string  `json:"resets_at"`
		Scope    *struct {
			Model *struct {
				DisplayName string `json:"display_name"`
			} `json:"model"`
		} `json:"scope"`
	} `json:"limits"`
	FiveHour *usageWindow `json:"five_hour"`
	SevenDay *usageWindow `json:"seven_day"`
}

type usageWindow struct {
	Utilization float64 `json:"utilization"`
	ResetsAt    string  `json:"resets_at"`
}

// usage says how much of the subscription's limits is used, and when each
// resets.
func (h *Handler) usage(ctx context.Context) (string, error) {
	answer, err := withAuth(h, ctx, func(using []option.RequestOption) (subscriptionUsage, error) {
		var answer subscriptionUsage
		err := h.client.Get(ctx, usagePath, nil, &answer, using...)

		return answer, err
	})

	if err != nil {
		return "", err
	}

	return describeUsage(answer, time.Now()), nil
}

// describeUsage writes one line per limit, with reset times in local time.
func describeUsage(answer subscriptionUsage, now time.Time) string {
	var lines []string

	for _, limit := range answer.Limits {
		name := limitName(limit.Kind)

		if limit.Scope != nil && limit.Scope.Model != nil && limit.Scope.Model.DisplayName != "" {
			name += ", " + limit.Scope.Model.DisplayName
		}

		line := fmt.Sprintf("- %s: %.0f%% used", name, limit.Percent)

		if limit.Severity != "" && limit.Severity != "normal" {
			line += " (" + limit.Severity + ")"
		}

		lines = append(lines, line+resets(limit.ResetsAt, now))
	}

	if len(answer.Limits) == 0 {
		if answer.FiveHour != nil {
			lines = append(lines, fmt.Sprintf("- Session (5 hours): %.0f%% used", answer.FiveHour.Utilization)+resets(answer.FiveHour.ResetsAt, now))
		}

		if answer.SevenDay != nil {
			lines = append(lines, fmt.Sprintf("- Weekly, all models: %.0f%% used", answer.SevenDay.Utilization)+resets(answer.SevenDay.ResetsAt, now))
		}
	}

	if len(lines) == 0 {
		return "Claude reported no limits for this subscription. Usage: " + usageURL
	}

	return "Claude subscription usage:\n" + strings.Join(lines, "\n") + "\nDetails: " + usageURL
}

// limitName names the kinds of limit Claude reports; a new kind shows by its
// own name.
func limitName(kind string) string {
	switch kind {
	case "session":
		return "Session (5 hours)"
	case "weekly_all":
		return "Weekly, all models"
	case "weekly_scoped":
		return "Weekly"
	}

	return strings.ReplaceAll(kind, "_", " ")
}

// resets says when a limit resets, or nothing when Claude did not say.
func resets(at string, now time.Time) string {
	when, err := time.Parse(time.RFC3339Nano, at)

	if err != nil {
		return ""
	}

	left := when.Sub(now).Round(time.Minute)

	if left <= 0 {
		return ", resets now"
	}

	return fmt.Sprintf(", resets %s (in %s)", when.Local().Format("Mon Jan 2 15:04"), strings.TrimSuffix(left.String(), "0s"))
}
