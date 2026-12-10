package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"bankingsync/enablebanking"
	"bankingsync/store"
)

type authCapture struct {
	mu     sync.Mutex
	access map[string]any
}

func (c *authCapture) extendedHistory(t *testing.T) (value any, sent bool) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.access == nil {
		t.Fatal("no POST /auth reached Enable Banking")
	}
	value, sent = c.access["transactions_extended_history"]
	return value, sent
}

func serverCapturingAuth(t *testing.T) (*Server, *store.Store, *authCapture) {
	t.Helper()
	st := openTestStore(t)
	_ = st.SetSetting("eb_pem_content", "pem")

	capture := &authCapture{}
	mux := http.NewServeMux()
	mux.HandleFunc("/auth", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Access map[string]any `json:"access"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		capture.mu.Lock()
		capture.access = body.Access
		capture.mu.Unlock()
		_, _ = w.Write([]byte(`{"url":"https://bank.example/auth"}`))
	})
	mux.HandleFunc("/aspsps", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"aspsps":[{"name":"Raiffeisenkasse","country":"IT"}]}`))
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	keyPEM := testRSAKeyPEM(t)
	eb := enablebanking.NewClient(
		func() (string, error) { return "test-app-id", nil },
		func() ([]byte, error) { return keyPEM, nil },
		nil,
		enablebanking.WithBaseURL(ts.URL),
	)
	srv, err := New(st, eb, func() bool { return true }, nil, TemplateFS)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	return srv, st, capture
}

func TestConnect_extendedHistoryFollowsTheCheckbox(t *testing.T) {
	for _, tc := range []struct {
		name     string
		field    []string
		wantSent bool
	}{
		{name: "field absent keeps the Enable Banking default", field: nil, wantSent: false},
		{name: "checkbox ticked keeps the Enable Banking default", field: []string{"off", "on"}, wantSent: false},
		{name: "checkbox cleared opts out", field: []string{"off"}, wantSent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, st, capture := serverCapturingAuth(t)
			form := url.Values{"bank_name": {"Raiffeisenkasse"}, "bank_country": {"IT"}, "psu_type": {"personal"}}
			if tc.field != nil {
				form["extended_history"] = tc.field
			}

			if w := post(t, srv, "/connect", form); w.Code != http.StatusOK {
				t.Fatalf("got %d: %s", w.Code, w.Body.String())
			}

			v, sent := capture.extendedHistory(t)
			if sent != tc.wantSent || (sent && v != false) {
				t.Errorf("transactions_extended_history sent=%v value=%#v, want sent=%v as false", sent, v, tc.wantSent)
			}
			if got, _ := st.GetSetting(pendingSkipHistoryKey); got != strconv.FormatBool(tc.wantSent) {
				t.Errorf("pending choice %q, want %v: the callback would store the wrong choice", got, tc.wantSent)
			}
		})
	}
}

func TestRenew_reusesTheStoredChoiceUnlessTheFormOverridesIt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stored   bool
		field    []string
		wantSent bool
	}{
		{name: "stored opt-out without form value", stored: true, field: nil, wantSent: true},
		{name: "stored default without form value", stored: false, field: nil, wantSent: false},
		{name: "form re-enables a stored opt-out", stored: true, field: []string{"off", "on"}, wantSent: false},
		{name: "form opts out of a stored default", stored: false, field: []string{"off"}, wantSent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, st, capture := serverCapturingAuth(t)
			id, err := st.AddBankAccount(store.NewBankAccount{
				SessionID: "s", AccountUID: "u", BankName: "Raiffeisenkasse", BankCountry: "IT",
				SessionExpiry: "2026-12-01T00:00:00Z", SkipExtendedHistory: tc.stored,
			})
			if err != nil {
				t.Fatalf("AddBankAccount: %v", err)
			}
			form := url.Values{"account_id": {strconv.FormatInt(id, 10)}}
			if tc.field != nil {
				form["extended_history"] = tc.field
			}

			if loc := post(t, srv, "/renew", form).Header().Get("Location"); loc != "/connect" {
				t.Fatalf("redirected to %q, want /connect with the authorisation link", loc)
			}

			v, sent := capture.extendedHistory(t)
			if sent != tc.wantSent || (sent && v != false) {
				t.Errorf("transactions_extended_history sent=%v value=%#v, want sent=%v as false", sent, v, tc.wantSent)
			}
			if got, _ := st.GetSetting(pendingSkipHistoryKey); got != strconv.FormatBool(tc.wantSent) {
				t.Errorf("pending choice %q, want %v", got, tc.wantSent)
			}
		})
	}
}

func TestFinishAuth_theChoiceReachesEveryAccountOfTheAuthorisation(t *testing.T) {
	srv, st := newTestServer(t)
	x := addRevolut(t, st, store.NewBankAccount{AccountUID: "old-x", IdentificationHash: "h-x"})
	y := addRevolut(t, st, store.NewBankAccount{AccountUID: "old-y", IdentificationHash: "h-y"})
	renewingAt(st, x)
	_ = st.SetSetting(pendingSkipHistoryKey, "true")

	finish(t, srv, &enablebanking.SessionResponse{SessionID: "new-sess", Accounts: []enablebanking.SessionAccount{
		{UID: "new-x", IdentificationHash: "h-x"},
		{UID: "new-y", IdentificationHash: "h-y"},
	}})

	for _, id := range []int64{x, y} {
		if !accountByID(t, st, id).SkipExtendedHistory {
			t.Errorf("account %d renewed without the opt-out; its next renewal would ask for extended history again", id)
		}
	}
	if got, _ := st.GetSetting(pendingSkipHistoryKey); got != "" {
		t.Errorf("pending choice %q left behind after the authorisation finished", got)
	}
}

func TestPickAccount_aNewConnectionStoresTheChoice(t *testing.T) {
	srv, st := newTestServer(t)
	authorisingAt(st, "Raiffeisenkasse", "IT")
	_ = st.SetSetting(pendingSkipHistoryKey, "true")

	if loc := finish(t, srv, &enablebanking.SessionResponse{SessionID: "sess-1", Accounts: []enablebanking.SessionAccount{
		{UID: "checking", IBAN: "IT60X0542811101000000123456"},
	}}).Header().Get("Location"); loc != "/pick-account" {
		t.Fatalf("redirected to %q, want /pick-account", loc)
	}
	if w := post(t, srv, "/pick-account", url.Values{"account_uid": {"checking"}}); w.Code != http.StatusFound {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}

	accounts, _ := st.GetAllBankAccounts()
	if len(accounts) != 1 || !accounts[0].SkipExtendedHistory {
		t.Fatalf("connected accounts %+v, want one that keeps the opt-out", accounts)
	}
	if got, _ := st.GetSetting(pendingAuthSkipHistoryKey); got != "" {
		t.Errorf("pending picker choice %q left behind", got)
	}
}

func TestCallback_aBankRefusalPointsAtTheExtendedHistoryOption(t *testing.T) {
	for _, tc := range []struct {
		name     string
		skipped  string
		wantHint bool
	}{
		{name: "requested", skipped: "false", wantHint: true},
		{name: "already skipped", skipped: "true", wantHint: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, st := newTestServer(t)
			_ = st.SetSetting("pending_session_state", "state-1")
			_ = st.SetSetting(pendingSkipHistoryKey, tc.skipped)

			loc := get(t, srv, "/callback?error=server_error&error_description=Authentication+failure&state=state-1").Header().Get("Location")
			target, err := url.Parse(loc)
			if err != nil || target.Path != "/connect" {
				t.Fatalf("redirected to %q, want /connect", loc)
			}
			msg := target.Query().Get("error")
			if !strings.Contains(msg, "server_error") || !strings.Contains(msg, "Authentication failure") {
				t.Errorf("error %q does not say what the bank reported", msg)
			}
			if got := strings.Contains(msg, "extended transaction history"); got != tc.wantHint {
				t.Errorf("hint shown = %v, want %v: %q", got, tc.wantHint, msg)
			}
		})
	}
}

func TestStatus_renewCheckboxShowsTheStoredChoice(t *testing.T) {
	srv, st := newTestServer(t)
	_, _ = st.AddBankAccount(store.NewBankAccount{
		SessionID: "s", AccountUID: "u", BankName: "Raiffeisenkasse", BankCountry: "IT",
		SessionExpiry: "2027-01-01T00:00:00Z", SkipExtendedHistory: true,
	})

	body := get(t, srv, "/status").Body.String()
	if !strings.Contains(body, `name="extended_history" value="on">`) {
		t.Error("renew form lacks an unticked extended history checkbox for an account that opted out")
	}
	if strings.Contains(body, `name="extended_history" value="on" checked`) {
		t.Error("renew form ticks extended history for an account that opted out")
	}
}

func TestConnect_offersTheExtendedHistoryOptionTickedByDefault(t *testing.T) {
	srv, _ := newTestServer(t)
	body := get(t, srv, "/connect").Body.String()
	if !strings.Contains(body, `name="extended_history" value="on" checked`) {
		t.Error("connect form lacks the extended history checkbox ticked by default")
	}
}
