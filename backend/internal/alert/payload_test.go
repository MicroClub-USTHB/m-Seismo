package alert

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func sampleAlert(event Event) Alert {
	return Alert{
		Event:         event,
		ProjectID:     uuid.MustParse("11111111-1111-1111-1111-111111111111"),
		Project:       "Shop",
		App:           "Shop iOS",
		IssueID:       uuid.MustParse("22222222-2222-2222-2222-222222222222"),
		IssueTitle:    "Crash in <Cart> & checkout",
		IssueURL:      "https://github.com/octo-org/shop/issues/7",
		Repository:    "octo-org/shop",
		Reports:       12,
		Threshold:     10,
		WindowMinutes: 60,
		SentAt:        time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC),
	}
}

func TestSlackMessage(t *testing.T) {
	body, err := encode(KindSlack, sampleAlert(EventSpike))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	want := "*Spike: 12 reports in 1 hour*\n" +
		"Shop · Shop iOS · octo-org/shop\n" +
		"<https://github.com/octo-org/shop/issues/7|Crash in &lt;Cart&gt; &amp; checkout>"
	if len(got) != 1 || got["text"] != want {
		t.Errorf("slack body = %v\nwant text %q", got, want)
	}
}

func TestTeamsMessage(t *testing.T) {
	body, err := encode(KindTeams, sampleAlert(EventNewIssue))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Type        string `json:"type"`
		Attachments []struct {
			ContentType string `json:"contentType"`
			Content     struct {
				Type    string `json:"type"`
				Version string `json:"version"`
				Body    []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"body"`
				Actions []struct {
					Type string `json:"type"`
					URL  string `json:"url"`
				} `json:"actions"`
			} `json:"content"`
		} `json:"attachments"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.Type != "message" || len(got.Attachments) != 1 || got.Attachments[0].ContentType != "application/vnd.microsoft.card.adaptive" {
		t.Fatalf("not a Teams card message: %s", body)
	}
	card := got.Attachments[0].Content
	if card.Type != "AdaptiveCard" || len(card.Body) != 3 || card.Body[0].Text != "New issue" || card.Body[2].Text != "Crash in <Cart> & checkout" {
		t.Errorf("card = %+v", card)
	}
	if len(card.Actions) != 1 || card.Actions[0].Type != "Action.OpenUrl" || card.Actions[0].URL != "https://github.com/octo-org/shop/issues/7" {
		t.Errorf("actions = %+v", card.Actions)
	}
}

func TestWebhookMessage(t *testing.T) {
	body, err := encode(KindWebhook, sampleAlert(EventSpike))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"event":"spike","test":false,"text":"Spike: 12 reports in 1 hour",` +
		`"project":{"id":"11111111-1111-1111-1111-111111111111","name":"Shop"},"app":"Shop iOS",` +
		`"issue":{"id":"22222222-2222-2222-2222-222222222222","title":"Crash in <Cart> & checkout","url":"https://github.com/octo-org/shop/issues/7","repository":"octo-org/shop"},` +
		`"spike":{"reports":12,"threshold":10,"window_minutes":60},"sent_at":"2026-12-11T10:00:00Z"}`
	// Compared as JSON: the encoder writes < > & as escapes.
	var gotJSON, wantJSON any
	if err := json.Unmarshal(body, &gotJSON); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wantJSON); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotJSON, wantJSON) {
		t.Errorf("webhook body =\n%s\nwant\n%s", body, want)
	}

	// The spike counts are left out of the other events.
	body, _ = encode(KindWebhook, sampleAlert(EventRegression))
	if strings.Contains(string(body), `"spike":`) || !strings.Contains(string(body), `"event":"regression"`) {
		t.Errorf("regression body = %s", body)
	}
}

func TestHeadline(t *testing.T) {
	a := sampleAlert(EventSpike)
	a.WindowMinutes = 90
	if got := a.headline(); got != "Spike: 12 reports in 90 minutes" {
		t.Errorf("headline = %q", got)
	}
	a = Alert{Event: EventNewIssue, Test: true}
	if got := a.headline(); got != "Test alert (New issue)" {
		t.Errorf("headline = %q", got)
	}
}
