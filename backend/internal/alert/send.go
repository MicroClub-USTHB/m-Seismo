package alert

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/apperr"
)

const (
	// sendTimeout bounds one request to a destination, from dial to the
	// end of the answer.
	sendTimeout = 5 * time.Second
	// maxAnswer is how much of a destination's answer is read.
	maxAnswer = 4 << 10
	maxURLLen = 2048
)

var errAddressNotAllowed = errors.New("the address is on a private or local network")

// notPublic lists what netip's own checks (loopback, private, link-local,
// multicast, unspecified) leave out.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // shared address space, used for some cloud metadata
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64, reaches IPv4 addresses
}

// publicAddr tells whether an address is on the public internet. Alerts
// go to addresses owners typed, so they must not reach the backend's own
// network: its loopback, its private ranges or the cloud metadata service.
func publicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsMulticast() || a.IsUnspecified() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// Sender posts alerts to the addresses owners gave.
type Sender struct {
	client *http.Client
	// insecure accepts http and private addresses; see NewSender.
	insecure bool
}

// NewSender returns a Sender that only reaches https addresses on the
// public internet. allowInsecure (alerts.allow_insecure_urls) also
// accepts http and private or local addresses, for development and for a
// deployment whose chat server is on its own network.
func NewSender(allowInsecure bool) *Sender {
	dialer := &net.Dialer{Timeout: sendTimeout}
	if !allowInsecure {
		// Checked on the address being connected to, so after DNS: a name
		// that resolves to a private address is refused too, and it can't
		// resolve to something else between the check and the connection.
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !publicAddr(ap.Addr()) {
				return errAddressNotAllowed
			}
			return nil
		}
	}
	return &Sender{
		insecure: allowInsecure,
		client: &http.Client{
			Timeout: sendTimeout,
			Transport: &http.Transport{
				// No proxy: it would do the connecting, past the check above.
				Proxy:               nil,
				DialContext:         dialer.DialContext,
				TLSHandshakeTimeout: sendTimeout,
				MaxIdleConns:        10,
				IdleConnTimeout:     30 * time.Second,
			},
			// A webhook has no reason to redirect, and a redirect could
			// point at another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Check validates an address an owner typed and returns it parsed. The
// address of a host name is only known, and checked, when sending.
func (s *Sender) Check(raw string) (*url.URL, error) {
	if len(raw) > maxURLLen {
		return nil, apperr.Invalid(fmt.Sprintf("url must be at most %d characters", maxURLLen))
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return nil, apperr.Invalid("url must be a valid https address")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !s.insecure) {
		return nil, apperr.Invalid("url must start with https://")
	}
	if u.User != nil {
		return nil, apperr.Invalid("url must not contain a user name or password")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !s.insecure && !publicAddr(ip) {
		return nil, apperr.Invalid("url must not point to a private or local address")
	}
	return u, nil
}

// Send posts a JSON body to the address. An error never contains the
// address, which is a secret: it is safe to log and to show to the owner.
func (s *Sender) Send(ctx context.Context, address string, body []byte) error {
	if _, err := s.Check(address); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return errors.New("the address is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "m-Seismo")

	resp, err := s.client.Do(req)
	if err != nil {
		// *url.Error prints the whole address; keep only the cause.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		if errors.Is(err, errAddressNotAllowed) {
			return errAddressNotAllowed
		}
		return fmt.Errorf("the destination could not be reached: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAnswer))

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("the destination answered %d", resp.StatusCode)
	}
	return nil
}
