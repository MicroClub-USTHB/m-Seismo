package worker

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/crashprovider"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ingest"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/issue"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/issuetemplate"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/observability"
	seismov1 "github.com/MicroClub-USTHB/m-Seismo/backend/internal/pb/seismo/v1"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/release"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/triage"
)

// Limits on what goes into an issue. GitHub refuses titles over 256
// characters and bodies over 65536.
const (
	maxTitle       = 256
	maxBody        = 60000
	maxSteps       = 30
	maxStackFrames = 100
	maxLogLines    = 50
	maxRequests    = 20
)

// reportInfo is what the issue says about the stored report, besides its
// payload.
type reportInfo struct {
	ID             uuid.UUID
	InstallationID uuid.UUID
	// ScreenshotURL is the private, expiring link to the report's
	// screenshot, empty when it sent none.
	ScreenshotURL string
	// ServerLogs is the coordinator's answer, nil when there is none.
	ServerLogs *seismov1.AggregateResult
	// Health is the service health snapshot (error rate, restarts,
	// configured CPU and memory, deployed version), empty when there is
	// none.
	Health             []healthRow
	CrashEvent         *crashprovider.Event
	ObservabilityLinks []observability.Link
	ReleaseCorrelation *release.CorrelatedRelease
	Triage             triage.Suggestion
}

// render turns a report into the draft of its issue.
func render(r *ingest.Report, info reportInfo) issue.Draft {
	var b strings.Builder

	if in := r.UserInput; in != nil {
		if in.Description != "" {
			b.WriteString(text(in.Description))
			b.WriteString("\n\n")
		}
		var tags []string
		if in.Category != "" {
			tags = append(tags, "**Category:** "+in.Category)
		}
		if in.Severity != "" {
			tags = append(tags, "**Severity:** "+in.Severity)
		}
		if len(tags) > 0 {
			b.WriteString(strings.Join(tags, " · "))
			b.WriteString("\n\n")
		}
	}

	b.WriteString(triageSection(info.Triage))

	b.WriteString(stepsSection(r))
	b.WriteString(crashSection(r, info))
	b.WriteString(environmentSection(r, info))
	b.WriteString(logsSection(r))

	// Bodies are never put in the issue, even when the SDK captured them.
	if reqs := last(r.NetworkRequests, maxRequests); len(reqs) > 0 {
		fmt.Fprintf(&b, "### Network requests (last %d)\n\n", len(reqs))
		lines := make([]string, len(reqs))
		for i, q := range reqs {
			status := "no response"
			if q.StatusCode != nil {
				status = fmt.Sprint(*q.StatusCode)
			}
			line := fmt.Sprintf("%s %s %s → %s", q.Timestamp, q.Method, q.URL, status)
			if q.DurationMS != nil {
				line += fmt.Sprintf(" (%d ms)", *q.DurationMS)
			}
			lines[i] = line
		}
		b.WriteString(code(strings.Join(lines, "\n")))
		b.WriteString("\n")
	}

	b.WriteString(observabilitySection(info.ObservabilityLinks))

	b.WriteString(footer(info))

	return issue.Draft{
		Title: truncate(title(r), maxTitle, "…"),
		Body:  truncate(b.String(), maxBody, "\n\n_(truncated)_"),
	}
}

// triageSection renders the "Auto-Triage Suggestions" callout block,
// empty when no suggestions are present.
func triageSection(s triage.Suggestion) string {
	if s.Severity == "" && s.Owner == "" && len(s.Labels) == 0 && s.Screen == "" && (s.AISummary == nil || (s.AISummary.Title == "" && s.AISummary.ProbableCause == "")) {
		return ""
	}

	var b strings.Builder
	b.WriteString("> [!NOTE]\n")
	b.WriteString("> 🤖 **Auto-Triage Suggestions**\n")
	b.WriteString(">\n")

	if s.Severity != "" {
		b.WriteString("> Suggested Severity: " + text(oneLine(s.Severity)))
		if s.SeverityReason != "" {
			fmt.Fprintf(&b, " (%s)", text(oneLine(s.SeverityReason)))
		}
		b.WriteString("\n")
	}
	if s.Owner != "" {
		b.WriteString("> Suggested Owner: " + oneLine(s.Owner))
		if s.OwnerReason != "" {
			fmt.Fprintf(&b, " (%s)", text(oneLine(s.OwnerReason)))
		}
		b.WriteString("\n")
	}
	if len(s.Labels) > 0 {
		formatted := make([]string, len(s.Labels))
		for i, l := range s.Labels {
			formatted[i] = "`" + text(oneLine(l)) + "`"
		}
		fmt.Fprintf(&b, "> Suggested Labels: %s\n", strings.Join(formatted, ", "))
	}
	if s.Screen != "" {
		fmt.Fprintf(&b, "> Active Screen: %s\n", text(oneLine(s.Screen)))
	}
	if s.AISummary != nil {
		if s.AISummary.Title != "" {
			fmt.Fprintf(&b, "> Suggested Title: %s\n", text(oneLine(s.AISummary.Title)))
		}
		if s.AISummary.ProbableCause != "" {
			fmt.Fprintf(&b, "> Probable Cause: %s\n", text(oneLine(s.AISummary.ProbableCause)))
		}
	}
	b.WriteString("\n")

	return b.String()
}

// stepsSection renders the "Steps to reproduce" markdown, empty when the
// report has no breadcrumbs.
func stepsSection(r *ingest.Report) string {
	var b strings.Builder
	if steps := last(r.Breadcrumbs, maxSteps); len(steps) > 0 {
		b.WriteString("### Steps to reproduce\n\n")
		for i, s := range steps {
			fmt.Fprintf(&b, "%d. %s _(%s)_\n", i+1, text(s.Message), s.Kind)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// crashSection renders the "Crash" markdown, empty when the report has
// neither a native crash, a linked Sentry event nor a Crashlytics crash.
func crashSection(r *ingest.Report, info reportInfo) string {
	var b strings.Builder
	crashlytics := info.CrashEvent
	if crashlytics != nil && crashlytics.Provider != "crashlytics" {
		crashlytics = nil
	}
	if r.Crash == nil && r.Sentry == nil && crashlytics == nil {
		return ""
	}
	b.WriteString("### Crash\n\n")
	if c := r.Crash; c != nil {
		fmt.Fprintf(&b, "**%s**", text(c.Type))
		if c.Reason != "" {
			b.WriteString(": " + text(c.Reason))
		}
		b.WriteString("\n\n")
		frames := c.StackTrace
		if len(frames) > maxStackFrames {
			frames = append(frames[:maxStackFrames:maxStackFrames], fmt.Sprintf("... %d more frames", len(c.StackTrace)-maxStackFrames))
		}
		b.WriteString(code(strings.Join(frames, "\n")))
		b.WriteString("\n")
	} else if event := info.CrashEvent; event != nil && event.Title != "" && crashlytics == nil {
		b.WriteString("**" + text(event.Title) + "**\n\n")
		if len(event.StackTrace) > 0 {
			b.WriteString(code(strings.Join(event.StackTrace[:min(len(event.StackTrace), maxStackFrames)], "\n")) + "\n")
		}
	}
	// The Crashlytics crash is shown even when the SDK sent its own: its
	// trace is the symbolicated one and the link opens the crash in Firebase.
	if event := crashlytics; event != nil {
		b.WriteString("#### Firebase Crashlytics\n\n")
		b.WriteString(crashlyticsDetails(event))
	}
	if ref := r.Sentry; ref != nil {
		fmt.Fprintf(&b, "**Sentry event:** `%s`\n\n", text(ref.EventID))
		if event := info.CrashEvent; event != nil && event.URL != "" {
			// The URL comes only from the validated per-app provider configuration.
			fmt.Fprintf(&b, "[View in Sentry](%s)\n\n", event.URL)
		}
	}
	return b.String()
}

// crashlyticsDetails renders a Crashlytics crash: title, trace and link.
func crashlyticsDetails(event *crashprovider.Event) string {
	var b strings.Builder
	if event.Title != "" {
		b.WriteString("**" + text(event.Title) + "**\n\n")
	}
	if len(event.StackTrace) > 0 {
		b.WriteString(code(strings.Join(event.StackTrace[:min(len(event.StackTrace), maxStackFrames)], "\n")) + "\n")
	}
	if event.URL != "" {
		// The URL comes from the Crashlytics API, not from the report.
		fmt.Fprintf(&b, "[View in Firebase Crashlytics](%s)\n\n", event.URL)
	}
	return b.String()
}

// crashFollowUpComment is the comment added once Crashlytics has the crash
// of a report whose issue was opened without it.
func crashFollowUpComment(reportID string, event *crashprovider.Event) string {
	var b strings.Builder
	b.WriteString("### Firebase Crashlytics\n\n")
	fmt.Fprintf(&b, "Crashlytics has now processed the crash of report `%s`.\n\n", text(reportID))
	b.WriteString(crashlyticsDetails(event))
	return b.String()
}

// environmentSection renders the "Environment" table.
func environmentSection(r *ingest.Report, info reportInfo) string {
	var b strings.Builder
	b.WriteString("### Environment\n\n")
	b.WriteString("| | |\n|---|---|\n")
	row := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "| %s | %s |\n", k, cell(v))
		}
	}
	if d := r.Device; d != nil {
		row("Device", d.Model)
		row("OS", strings.TrimSpace(d.OSName+" "+d.OSVersion))
		row("Locale", d.Locale)
		row("Network", d.NetworkType)
		row("Orientation", d.Orientation)
	}
	if rel := r.Release; rel != nil {
		relVal := fmt.Sprintf("%s (%s)", rel.Version, rel.Build)
		if rel.Build == "" {
			relVal = rel.Version
		}
		if rc := info.ReleaseCorrelation; rc != nil {
			var links []string
			if rc.ReleaseURL != "" {
				links = append(links, fmt.Sprintf("[Release Notes](%s)", rc.ReleaseURL))
			}
			if rc.CompareURL != "" {
				links = append(links, fmt.Sprintf("[Compare Changes](%s)", rc.CompareURL))
			}
			if rc.CommitURL != "" {
				links = append(links, fmt.Sprintf("[Commit](%s)", rc.CommitURL))
			}
			if len(links) > 0 {
				relVal += " · " + strings.Join(links, " · ")
			}
		}
		row("Release", relVal)
	}
	row("Platform", r.Platform)
	row("Environment", r.Environment)
	row("Mode", r.Mode)
	if s := r.SDK; s != nil {
		row("SDK", s.Name+" "+s.Version)
	}
	row("Trigger", r.Trigger)
	row("Occurred at", r.OccurredAt)
	for _, k := range sortedKeys(r.FeatureFlags) {
		row("Flag "+k, fmt.Sprint(r.FeatureFlags[k]))
	}
	for _, k := range sortedKeys(r.Experiments) {
		row("Experiment "+k, r.Experiments[k])
	}
	b.WriteString("\n")
	return b.String()
}

// observabilitySection renders deep-links to external observability tools.
func observabilitySection(links []observability.Link) string {
	if len(links) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("### Observability\n\n")
	for _, l := range links {
		fmt.Fprintf(&b, "* [%s](%s)\n", text(l.Name), l.URL)
	}
	b.WriteString("\n")
	return b.String()
}

// logsSection renders the "Logs" markdown, empty when the report has none.
func logsSection(r *ingest.Report) string {
	var b strings.Builder
	if logs := last(r.Logs, maxLogLines); len(logs) > 0 {
		fmt.Fprintf(&b, "### Logs (last %d)\n\n", len(logs))
		lines := make([]string, len(logs))
		for i, l := range logs {
			lines[i] = strings.TrimSpace(fmt.Sprintf("%s %s %s", l.Timestamp, strings.ToUpper(l.Level), l.Message))
		}
		b.WriteString(code(strings.Join(lines, "\n")))
		b.WriteString("\n")
	}
	return b.String()
}

// footer renders what every issue ends with, templated or not: server
// logs, the screenshot link and the "Opened by m-Seismo" line.
func footer(info reportInfo) string {
	var b strings.Builder
	renderServerLogs(&b, info.ServerLogs)
	renderHealth(&b, info.Health)
	if info.ScreenshotURL != "" {
		fmt.Fprintf(&b, "[Screenshot](%s) _(link expires; only people with access to this issue should open it)_\n\n", info.ScreenshotURL)
	}
	b.WriteString("---\n")
	fmt.Fprintf(&b, "<sub>Opened by m-Seismo · report `%s` · installation `%s`</sub>\n", info.ID, info.InstallationID)
	return b.String()
}

// templateData is what a project's custom issue template (FR-50) can use.
func templateData(r *ingest.Report, info reportInfo) issuetemplate.TemplateData {
	return issuetemplate.TemplateData{
		Title:         title(r),
		Steps:         stepsSection(r),
		Crash:         crashSection(r, info),
		Environment:   environmentSection(r, info),
		Logs:          logsSection(r),
		Observability: observabilitySection(info.ObservabilityLinks),
		Triage:        triageSection(info.Triage),
	}
}

// renderWithTemplate renders titleTpl and bodyTpl (FR-50) against the
// report, appending the same footer render would. The caller falls back
// to render on error, so a bad template never loses the issue.
func renderWithTemplate(titleTpl, bodyTpl string, r *ingest.Report, info reportInfo) (issue.Draft, error) {
	t, body, err := issuetemplate.Render(titleTpl, bodyTpl, templateData(r, info))
	if err != nil {
		return issue.Draft{}, fmt.Errorf("worker: render issue template: %w", err)
	}
	return issue.Draft{
		Title: truncate(oneLine(t), maxTitle, "…"),
		Body:  truncate(body+footer(info), maxBody, "\n\n_(truncated)_"),
	}, nil
}

// title is the reporter's title, or one made from the report.
func title(r *ingest.Report) string {
	if in := r.UserInput; in != nil && strings.TrimSpace(in.Title) != "" {
		return oneLine(in.Title)
	}
	if c := r.Crash; c != nil {
		t := "Crash: " + c.Type
		if c.Reason != "" {
			t += ": " + c.Reason
		}
		return oneLine(t)
	}
	t := "Report from " + r.Platform
	if r.Release != nil {
		t += " " + r.Release.Version
	}
	return oneLine(t + " (" + r.Trigger + ")")
}

// text makes reporter-written text safe to put in markdown: an "@" would
// notify a GitHub user, so it is followed by a zero-width space.
func text(s string) string {
	return strings.ReplaceAll(s, "@", "@\u200b")
}

// cell is text for a table cell, on one line and without column breaks.
func cell(s string) string {
	return strings.ReplaceAll(text(oneLine(s)), "|", `\|`)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// code fences s with more backticks than it contains in a row, so its
// content can't close the block.
func code(s string) string {
	fence, run := 3, 0
	for _, c := range s {
		if c == '`' {
			run++
			fence = max(fence, run+1)
		} else {
			run = 0
		}
	}
	f := strings.Repeat("`", fence)
	return f + "\n" + s + "\n" + f + "\n"
}

// truncate cuts s to at most n bytes, ending with more, without splitting
// a character.
func truncate(s string, n int, more string) string {
	if len(s) <= n {
		return s
	}
	cut := n - len(more)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + more
}

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

func last[T any](s []T, n int) []T {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}
