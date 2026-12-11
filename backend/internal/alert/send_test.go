package alert

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8":                true,
		"2606:4700:4700::1111":   true,
		"127.0.0.1":              false,
		"::1":                    false,
		"10.1.2.3":               false,
		"172.16.0.1":             false,
		"192.168.1.1":            false,
		"169.254.169.254":        false, // cloud metadata
		"100.100.100.200":        false, // cloud metadata in the shared range
		"0.0.0.0":                false,
		"::":                     false,
		"fe80::1":                false,
		"fd00:ec2::254":          false,
		"224.0.0.1":              false,
		"255.255.255.255":        false,
		"::ffff:127.0.0.1":       false, // IPv4 written as IPv6
		"::ffff:169.254.169.254": false,
		"64:ff9b::7f00:1":        false, // NAT64 to 127.0.0.1
	} {
		if got := publicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("publicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestCheck(t *testing.T) {
	strict, insecure := NewSender(false), NewSender(true)
	for _, tc := range []struct {
		url                string
		strictOK, insecure bool
	}{
		{"https://hooks.slack.com/services/T0/B0/xyz", true, true},
		{"https://example.com:8443/hook?token=1", true, true},
		{"http://example.com/hook", false, true},
		{"https://127.0.0.1/hook", false, true},
		{"https://[::1]/hook", false, true},
		{"https://169.254.169.254/latest/meta-data", false, true},
		{"https://10.0.0.5/hook", false, true},
		{"https://user:pass@example.com/hook", false, false},
		{"ftp://example.com/hook", false, false},
		{"file:///etc/passwd", false, false},
		{"https:///hook", false, false},
		{"not a url", false, false},
		{"", false, false},
		{"https://example.com/" + strings.Repeat("a", maxURLLen), false, false},
	} {
		if _, err := strict.Check(tc.url); (err == nil) != tc.strictOK {
			t.Errorf("strict Check(%q) = %v, want ok %v", tc.url, err, tc.strictOK)
		}
		if _, err := insecure.Check(tc.url); (err == nil) != tc.insecure {
			t.Errorf("insecure Check(%q) = %v, want ok %v", tc.url, err, tc.insecure)
		}
	}
}

// counting serves h and counts the requests it got.
func counting(t *testing.T, tls bool, h http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		h(w, r)
	})
	srv := httptest.NewUnstartedServer(handler)
	if tls {
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestSendPostsJSON(t *testing.T) {
	var got struct{ method, contentType, body string }
	srv, hits := counting(t, false, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.method, got.contentType, got.body = r.Method, r.Header.Get("Content-Type"), string(b)
		w.WriteHeader(http.StatusAccepted) // Teams workflows answer 202
	})
	if err := NewSender(true).Send(context.Background(), srv.URL+"/hook", []byte(`{"text":"hi"}`)); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 || got.method != http.MethodPost || got.contentType != "application/json" || got.body != `{"text":"hi"}` {
		t.Errorf("hits %d, request %+v", hits.Load(), got)
	}
}

func TestSendRefusesLocalAddresses(t *testing.T) {
	srv, hits := counting(t, true, func(http.ResponseWriter, *http.Request) {})
	strict := NewSender(false)

	// By address: refused before anything is sent.
	if err := strict.Send(context.Background(), srv.URL+"/hook", nil); err == nil {
		t.Error("sent to a loopback address")
	}
	// By name: "localhost" passes the check on the text and is refused
	// when it resolves to loopback.
	byName := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/hook"
	if err := strict.Send(context.Background(), byName, nil); !errors.Is(err, errAddressNotAllowed) {
		t.Errorf("localhost: err = %v, want errAddressNotAllowed", err)
	}
	// Plain http is refused too.
	plain, plainHits := counting(t, false, func(http.ResponseWriter, *http.Request) {})
	if err := strict.Send(context.Background(), plain.URL, nil); err == nil {
		t.Error("sent over plain http")
	}
	if hits.Load() != 0 || plainHits.Load() != 0 {
		t.Errorf("the servers got %d and %d requests, want none", hits.Load(), plainHits.Load())
	}
}

func TestSendDoesNotFollowRedirects(t *testing.T) {
	target, targetHits := counting(t, false, func(http.ResponseWriter, *http.Request) {})
	srv, _ := counting(t, false, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	})
	err := NewSender(true).Send(context.Background(), srv.URL, nil)
	if err == nil || !strings.Contains(err.Error(), "307") {
		t.Errorf("err = %v, want the 307 reported as a failure", err)
	}
	if targetHits.Load() != 0 {
		t.Error("the redirect was followed")
	}
}

func TestSendErrorsLeaveTheAddressOut(t *testing.T) {
	const secret = "s3cr3t-token"
	s := NewSender(true)

	srv, _ := counting(t, false, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	refused := httptest.NewServer(http.NotFoundHandler())
	refused.Close() // nothing listens there any more

	for _, address := range []string{srv.URL + "/" + secret, refused.URL + "/" + secret} {
		err := s.Send(context.Background(), address, nil)
		if err == nil {
			t.Fatalf("Send to %s succeeded", address)
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the error shows the address: %v", err)
		}
	}
}

func TestSendReadsALimitedAnswer(t *testing.T) {
	srv, _ := counting(t, false, func(w http.ResponseWriter, _ *http.Request) {
		// Far more than maxAnswer, never ending until the client leaves.
		chunk := make([]byte, 64<<10)
		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	if err := NewSender(true).Send(context.Background(), srv.URL, nil); err != nil {
		t.Errorf("err = %v, want the answer cut short without an error", err)
	}
}
