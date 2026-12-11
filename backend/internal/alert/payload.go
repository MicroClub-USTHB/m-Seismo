package alert

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Event is what an alert is about.
type Event string

const (
	// EventNewIssue is a bug that got a new issue.
	EventNewIssue Event = "new_issue"
	// EventRegression is a closed bug that came back.
	EventRegression Event = "regression"
	// EventSpike is one bug reported more than a set number of times in a
	// set period.
	EventSpike Event = "spike"
)

var allEvents = []Event{EventNewIssue, EventRegression, EventSpike}

// Kind is the message format of a destination.
const (
	KindSlack   = "slack"
	KindTeams   = "teams"
	KindWebhook = "webhook"
)

// Alert is one message, before it is written in a destination's format.
type Alert struct {
	Event Event
	// Test marks the message of the "send a test alert" action.
	Test bool

	ProjectID uuid.UUID
	Project   string
	App       string

	IssueID    uuid.UUID
	IssueTitle string
	IssueURL   string
	Repository string

	// Spike only: Reports in the last WindowMinutes, more than Threshold.
	Reports       int
	Threshold     int
	WindowMinutes int

	SentAt time.Time
}

// headline says what happened, in a few words.
func (a Alert) headline() string {
	var h string
	switch a.Event {
	case EventRegression:
		h = "Regression"
	case EventSpike:
		h = fmt.Sprintf("Spike: %d reports in %s", a.Reports, minutes(a.WindowMinutes))
	default:
		h = "New issue"
	}
	if a.Test {
		h = "Test alert (" + h + ")"
	}
	return h
}

// where names the project, the app and the repository of the issue.
func (a Alert) where() string {
	parts := []string{a.Project}
	if a.App != "" {
		parts = append(parts, a.App)
	}
	if a.Repository != "" {
		parts = append(parts, a.Repository)
	}
	return strings.Join(parts, " · ")
}

func minutes(n int) string {
	switch {
	case n == 1:
		return "1 minute"
	case n == 60:
		return "1 hour"
	case n%60 == 0:
		return fmt.Sprintf("%d hours", n/60)
	default:
		return fmt.Sprintf("%d minutes", n)
	}
}

// encode writes the alert in the format of a destination kind.
func encode(kind string, a Alert) ([]byte, error) {
	switch kind {
	case KindSlack:
		return json.Marshal(slackMessage(a))
	case KindTeams:
		return json.Marshal(teamsMessage(a))
	default:
		return json.Marshal(webhookMessage(a))
	}
}

// slackEscaper escapes the three characters Slack reads as markup.
var slackEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// slackMessage is the body of a Slack incoming webhook.
func slackMessage(a Alert) map[string]string {
	esc := slackEscaper.Replace
	title := esc(a.IssueTitle)
	if a.IssueURL != "" {
		// "|" and ">" would end the link early.
		link := strings.NewReplacer("|", "%7C", ">", "%3E", "<", "%3C").Replace(a.IssueURL)
		title = "<" + link + "|" + title + ">"
	}
	return map[string]string{"text": "*" + esc(a.headline()) + "*\n" + esc(a.where()) + "\n" + title}
}

// teamsMessage is the body a Teams Workflows webhook ("When a Teams
// webhook request is received") posts as a card. Office 365 connector
// webhooks, which took a different body, are retired.
func teamsMessage(a Alert) map[string]any {
	card := map[string]any{
		"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
		"type":    "AdaptiveCard",
		"version": "1.2",
		"body": []map[string]any{
			{"type": "TextBlock", "text": a.headline(), "weight": "Bolder", "size": "Medium", "wrap": true},
			{"type": "TextBlock", "text": a.where(), "isSubtle": true, "wrap": true},
			{"type": "TextBlock", "text": a.IssueTitle, "wrap": true},
		},
	}
	if a.IssueURL != "" {
		card["actions"] = []map[string]any{{"type": "Action.OpenUrl", "title": "Open the issue", "url": a.IssueURL}}
	}
	return map[string]any{
		"type": "message",
		"attachments": []map[string]any{{
			"contentType": "application/vnd.microsoft.card.adaptive",
			"contentUrl":  nil,
			"content":     card,
		}},
	}
}

// webhookBody is the JSON posted to a destination of kind "webhook".
type webhookBody struct {
	Event   Event         `json:"event"`
	Test    bool          `json:"test"`
	Text    string        `json:"text"`
	Project webhookNamed  `json:"project"`
	App     string        `json:"app"`
	Issue   webhookIssue  `json:"issue"`
	Spike   *webhookSpike `json:"spike,omitempty"`
	SentAt  time.Time     `json:"sent_at"`
}

type webhookNamed struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

type webhookIssue struct {
	ID         uuid.UUID `json:"id"`
	Title      string    `json:"title"`
	URL        string    `json:"url"`
	Repository string    `json:"repository"`
}

type webhookSpike struct {
	Reports       int `json:"reports"`
	Threshold     int `json:"threshold"`
	WindowMinutes int `json:"window_minutes"`
}

func webhookMessage(a Alert) webhookBody {
	b := webhookBody{
		Event:   a.Event,
		Test:    a.Test,
		Text:    a.headline(),
		Project: webhookNamed{ID: a.ProjectID, Name: a.Project},
		App:     a.App,
		Issue:   webhookIssue{ID: a.IssueID, Title: a.IssueTitle, URL: a.IssueURL, Repository: a.Repository},
		SentAt:  a.SentAt.UTC(),
	}
	if a.Event == EventSpike {
		b.Spike = &webhookSpike{Reports: a.Reports, Threshold: a.Threshold, WindowMinutes: a.WindowMinutes}
	}
	return b
}
