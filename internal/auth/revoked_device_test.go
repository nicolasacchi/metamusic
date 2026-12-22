package auth

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// deviceBrowser is a paired browser: a cookie jar in front of the middleware and the pairing pages, redirects not followed.
type deviceBrowser struct {
	t    *testing.T
	base string
	c    *http.Client
}

func pairBrowser(t *testing.T, mode string) (*deviceBrowser, *DeviceStore, string) {
	t.Helper()
	ds, _ := newDevices(t)
	c, s := cfg(mode)
	mux := http.NewServeMux()
	pairing := PairingHandler(PairingOptions{Cfg: c, Devices: ds, Sessions: fakeSessions{}, FailDelay: time.Millisecond})
	for _, p := range []string{"/start", "/pair", "/auth/pair"} {
		mux.Handle(p, pairing)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "app") })
	srv := httptest.NewTLSServer(Middleware(c, s, Verifiers{Tokens: fakeTokens{}, Sessions: fakeSessions{}, Devices: ds})(mux))
	t.Cleanup(srv.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := srv.Client()
	client.Jar = jar
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	b := &deviceBrowser{t: t, base: srv.URL, c: client}

	code, _, err := ds.CreatePairingCode(context.Background(), human, "Phone")
	if err != nil {
		t.Fatal(err)
	}
	if status, loc, _ := b.do("POST", "/auth/pair", url.Values{"code": {code}}); status != 303 || loc != "/" {
		t.Fatalf("pairing: %d %q", status, loc)
	}
	list, err := ds.List(context.Background(), human)
	if err != nil || len(list) != 1 {
		t.Fatalf("devices: %v %v", list, err)
	}
	return b, ds, list[0].ID
}

func (b *deviceBrowser) do(method, path string, form url.Values) (status int, location, body string) {
	b.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, b.base+path, strings.NewReader(form.Encode()))
	if err != nil {
		b.t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	res, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	return res.StatusCode, res.Header.Get("Location"), string(raw)
}

func (b *deviceBrowser) deviceCookie() string {
	b.t.Helper()
	u, err := url.Parse(b.base)
	if err != nil {
		b.t.Fatal(err)
	}
	for _, c := range b.c.Jar.Cookies(u) {
		if c.Name == DeviceCookie {
			return c.Value
		}
	}
	return ""
}

// The expired start page can outlive the state it reports (another tab paired the browser again, Back, an old link): on a
// live device neither the page nor its sign-in button may cost the browser its valid cookie.
func TestStart_ExpiredPageOnLiveDeviceKeepsIt(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"proxy", "local"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			b, ds, id := pairBrowser(t, mode)
			if _, err := ds.Revoke(ctx, human, id); err != nil {
				t.Fatal(err)
			}
			if status, _, body := b.do("GET", "/start?expired=1", nil); status != 200 || !strings.Contains(body, "session ended") {
				t.Fatalf("revoked: %d %s", status, body)
			}
			code, _, err := ds.CreatePairingCode(ctx, human, "Phone again")
			if err != nil {
				t.Fatal(err)
			}
			if status, loc, _ := b.do("POST", "/auth/pair", url.Values{"code": {code}}); status != 303 || loc != "/" {
				t.Fatalf("pairing again: %d %q", status, loc)
			}
			live := b.deviceCookie()

			if status, loc, _ := b.do("POST", "/start", url.Values{}); status != 303 || loc != "/" {
				t.Errorf("sign-in button of the stale tab: %d %q", status, loc)
			}
			if got := b.deviceCookie(); got != live {
				t.Errorf("the live device cookie was dropped or changed (kept: %v)", got != "")
			}
			if status, loc, _ := b.do("GET", "/start?expired=1", nil); status != 302 || loc != "/" {
				t.Errorf("expired page on a live device: %d %q", status, loc)
			}
			if status, _, body := b.do("GET", "/library", nil); status != 200 || body != "app" {
				t.Errorf("the live device lost the app: %d %s", status, body)
			}
		})
	}
}

// A cookie that could not be checked is not known to be dead: it is kept and the failure is reported.
func TestStart_SignInKeepsDeviceItCannotCheck(t *testing.T) {
	t.Parallel()
	b, ds, _ := pairBrowser(t, "proxy")
	live := b.deviceCookie()
	if err := ds.st.R.Close(); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := b.do("POST", "/start", url.Values{}); status != 500 {
		t.Errorf("status %d, want 500", status)
	}
	if b.deviceCookie() != live {
		t.Error("an unverified device cookie was dropped")
	}
}

// Whichever request of a revoked device meets the revocation first (a background API call, another tab's navigation, a
// navigation that is itself replaced), the next navigation still ends on the expired start page, until the user signs in.
func TestRevokedDevice_EveryNavigationEndsOnExpiredStart(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"proxy", "local"} {
		for name, before := range map[string][]string{
			"navigation first":          nil,
			"API call first":            {"/api/tracks"},
			"several API calls first":   {"/api/tracks", "/api/duels"},
			"another navigation first":  {"/library"},
			"another tab on start page": {"/library", "/start?expired=1"},
		} {
			t.Run(mode+"/"+name, func(t *testing.T) {
				t.Parallel()
				b, ds, id := pairBrowser(t, mode)
				if status, _, body := b.do("GET", "/library", nil); status != 200 || body != "app" {
					t.Fatalf("before the revocation: %d %s", status, body)
				}
				if _, err := ds.Revoke(context.Background(), human, id); err != nil {
					t.Fatal(err)
				}
				for _, p := range before {
					status, _, body := b.do("GET", p, nil)
					if strings.HasPrefix(p, "/api/") && (status != 401 || !strings.Contains(body, `"code":"UNAUTHENTICATED"`)) {
						t.Fatalf("%s: %d %s", p, status, body)
					}
					if body == "app" {
						t.Fatalf("%s: a revoked device reached the app", p)
					}
				}
				status, loc, body := b.do("GET", "/library", nil)
				if status != 303 || loc != "/start?expired=1" {
					t.Fatalf("navigation: %d %q %s", status, loc, body)
				}
				if status, _, body = b.do("GET", loc, nil); status != 200 || !strings.Contains(body, "session ended") {
					t.Fatalf("start page: %d %s", status, body)
				}

				// "Continue with sign-in" drops the dead cookie: the edge routes on it, so sign-in could never start otherwise
				if status, _, _ = b.do("POST", "/start", url.Values{}); status != 303 {
					t.Fatalf("sign-in: %d", status)
				}
				if b.deviceCookie() != "" {
					t.Fatal("the device cookie survived the choice to sign in")
				}
				// the next navigation is an ordinary signed-out one: the login form, or the app's 401 where the edge signs in
				status, loc, body = b.do("GET", "/library", nil)
				if mode == "local" && (status != 303 || loc != "/auth/login") || mode == "proxy" && (status != 401 || body != "Not authenticated") {
					t.Fatalf("after choosing to sign in: %d %q %s", status, loc, body)
				}
			})
		}
	}
}

// The API refusal names a dead device session, so the SPA can leave for the start page from pages (/human/) where a reload
// would not read the cookie; a request with no device cookie gets the plain refusal.
func TestRevokedDevice_APIRefusalNamesTheReason(t *testing.T) {
	t.Parallel()
	b, ds, id := pairBrowser(t, "proxy")
	if _, err := ds.Revoke(context.Background(), human, id); err != nil {
		t.Fatal(err)
	}
	const reason = `"reason":"device_session_ended"`
	if status, _, body := b.do("GET", "/api/tracks", nil); status != 401 || !strings.Contains(body, reason) {
		t.Fatalf("revoked device: %d %s", status, body)
	}
	if status, _, body := b.do("GET", "/human/api/tokens", nil); status != 401 || strings.Contains(body, reason) {
		t.Fatalf("the cookie is never read under /human/: %d %s", status, body)
	}
	b.c.Jar = nil
	if status, _, body := b.do("GET", "/api/tracks", nil); status != 401 || strings.Contains(body, reason) {
		t.Fatalf("no cookie: %d %s", status, body)
	}
}
