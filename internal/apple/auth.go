package apple

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"time"
)

const widgetKey = "d39ba9916b7251055b22c7f910e2ea796ee65e98b2ddecea8f5dde8d9d1a815d"

// Delivery is how Apple sends the verification code.
type Delivery string

const (
	DeliveryNone   Delivery = ""
	DeliveryDevice Delivery = "device"
	DeliverySMS    Delivery = "sms"
)

// Auth is the sign-in state machine. Two rules hold throughout: the password
// is only ever sent by SignIn, and a code is only ever requested by
// RequestCode. Neither is called on a timer or retried.
type Auth struct {
	s     *session
	idmsa string
	auth  string
	setup string
	dial  func(ctx context.Context, url, origin string) (bridgeSocket, error)

	mu       sync.Mutex // guards data and params
	data     dict
	params   map[string]string
	pcs      bool
	boot     *bootContext
	bridge   *bridgeState
	delivery Delivery
	pending  bool
}

func newUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// Open loads the saved session for an Apple ID. It contacts no one.
func Open(appleID string, store SessionStore) (*Auth, error) {
	s, err := openSession(appleID, "https://www.icloud.com", store)
	if err != nil {
		return nil, err
	}
	a := &Auth{s: s, idmsa: "https://idmsa.apple.com", setup: "https://setup.icloud.com/setup/ws/1", dial: dialPush}
	a.auth = a.idmsa + "/appleauth/auth"
	if s.get("client_id") == "" {
		s.set("client_id", newUUID())
	}
	a.params = map[string]string{"clientBuildNumber": "2534Project66", "clientMasteringNumber": "2534B22", "clientId": s.get("client_id")}
	return a, nil
}

// Flush saves the session if it changed.
func (a *Auth) Flush() error { return a.s.flush() }

func (a *Auth) setData(d dict) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.data = d
	if id := str(sub(d, "dsInfo"), "dsid"); id != "" {
		a.params["dsid"] = id
	}
}

func (a *Auth) query() map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]string, len(a.params)+2)
	for k, v := range a.params {
		out[k] = v
	}
	return out
}

func (a *Auth) trusted() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return flag(a.data, "hsaTrustedBrowser")
}

func (a *Auth) service(name string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if u := str(sub(sub(a.data, "webservices"), name), "url"); u != "" {
		return u, nil
	}
	return "", fmt.Errorf("%w: no %s service in the session", ErrAuthRequired, name)
}

func (a *Auth) headers(accept string) map[string]string {
	id := a.s.get("client_id")
	h := map[string]string{
		"Accept":                           accept,
		"Content-Type":                     "application/json",
		"X-Apple-OAuth-Client-Id":          widgetKey,
		"X-Apple-OAuth-Client-Type":        "firstPartyAuth",
		"X-Apple-OAuth-Redirect-URI":       "https://www.icloud.com",
		"X-Apple-OAuth-Require-Grant-Code": "true",
		"X-Apple-OAuth-Response-Mode":      "web_message",
		"X-Apple-OAuth-Response-Type":      "code",
		"X-Apple-OAuth-State":              id,
		"X-Apple-Widget-Key":               widgetKey,
		"X-Apple-Frame-Id":                 id,
		"X-Apple-FD-Client-Info":           `{"U":"` + userAgent + `","L":"en-US","Z":"GMT+00:00","V":"1.1","F":""}`,
		"Referer":                          a.idmsa,
	}
	for k, name := range map[string]string{"scnt": "scnt", "session_id": "X-Apple-ID-Session-Id", "auth_attributes": "X-Apple-Auth-Attributes"} {
		if v := a.s.get(k); v != "" {
			h[name] = v
		}
	}
	return h
}

const acceptAuth = "application/json, text/javascript"

// refused reports whether err is Apple saying no, as opposed to a network
// failure, which says nothing about the session.
func refused(err error) bool {
	var api *APIError
	if errors.As(err, &api) {
		return api.Status < 500 && api.Status != 429
	}
	for _, e := range []error{ErrAuthRequired, ErrTwoFactor, ErrLogin} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// Resume re-establishes the session from stored tokens. It never sends the
// password and never causes a code. False means a sign-in is needed; an error
// means the question could not be answered (offline, server trouble).
func (a *Auth) Resume(ctx context.Context) (bool, error) {
	if a.s.get("session_token") == "" {
		return false, nil
	}
	defer a.s.flush()
	if a.s.cookie("X-APPLE-WEBAUTH-TOKEN") != "" {
		res, err := a.s.do(ctx, "POST", a.setup+"/validate", request{headers: map[string]string{"Content-Type": ""}, json: jsonNull{}})
		if err == nil {
			a.setData(res.dict())
			if a.trusted() {
				return true, nil
			}
		} else if !refused(err) {
			return false, err
		}
	}
	switch err := a.accountLogin(ctx); {
	case err == nil:
		return a.trusted(), nil
	case errors.Is(err, ErrTerms):
		return false, err
	case refused(err):
		return false, nil
	default:
		return false, err
	}
}

// SignIn signs in with the password. ErrTwoFactor means it was right and a
// code is needed: call RequestCode once the user is ready to type it.
func (a *Auth) SignIn(ctx context.Context, password string) error {
	if ok, err := a.Resume(ctx); err != nil || ok {
		return err
	}
	defer a.s.flush()
	if err := a.srp(ctx, password); err != nil {
		return err
	}
	err := a.accountLogin(ctx)
	if errors.Is(err, ErrTwoFactor) || a.pending && (err == nil || errors.Is(err, ErrLogin)) {
		a.pending = true
		return ErrTwoFactor
	}
	return err
}

func (a *Auth) srp(ctx context.Context, password string) error {
	id := a.s.get("client_id")
	if _, err := a.s.do(ctx, "GET", a.auth+"/authorize/signin", request{params: map[string]string{
		"frame_id": id, "skVersion": "7", "iframeid": id, "client_id": widgetKey, "response_type": "code",
		"redirect_uri": "https://www.icloud.com", "response_mode": "web_message", "state": id, "authVersion": "latest",
	}}); err != nil {
		return err
	}
	client, err := newSRPClient(a.s.account, nil)
	if err != nil {
		return err
	}
	enc := base64.StdEncoding.EncodeToString
	res, err := a.s.do(ctx, "POST", a.auth+"/signin/init", request{headers: a.headers(acceptAuth), json: obj{
		{"a", enc(client.A.Bytes())}, {"accountName", a.s.account}, {"protocols", srpProtocols}}})
	if err != nil {
		return fmt.Errorf("could not start the sign-in: %w", err)
	}
	d := res.dict()
	salt, err1 := base64.StdEncoding.DecodeString(str(d, "salt"))
	B, err2 := base64.StdEncoding.DecodeString(str(d, "b"))
	iter, ok := num(d, "iteration")
	if err1 != nil || err2 != nil || !ok || len(salt) == 0 {
		return errors.New("could not start the sign-in: unexpected answer from Apple")
	}
	proof, err := client.process(password, srpChallenge{salt, B, int(iter), str(d, "protocol")})
	if err != nil {
		return err
	}
	trust := []any{}
	if t := a.s.get("trust_token"); t != "" {
		trust = append(trust, t)
	}
	_, err = a.s.do(ctx, "POST", a.auth+"/signin/complete", request{
		params: map[string]string{"isRememberMeEnabled": "true"}, headers: a.headers(acceptAuth),
		json: obj{{"accountName", a.s.account}, {"c", d["c"]}, {"m1", enc(proof.M1)}, {"m2", enc(proof.M2)},
			{"rememberMe", true}, {"trustTokens", trust}}})
	var api *APIError
	switch {
	case errors.Is(err, ErrTwoFactor):
		a.pending = true
		return a.loadOptions(ctx)
	case errors.As(err, &api) && refused(err):
		return fmt.Errorf("%w: %w", ErrLogin, err)
	}
	return err
}

func (a *Auth) accountLogin(ctx context.Context) error {
	token := a.s.get("session_token")
	if token == "" {
		return fmt.Errorf("%w: no session token", ErrLogin)
	}
	var country any
	if c := a.s.get("account_country"); c != "" {
		country = c
	}
	res, err := a.s.do(ctx, "POST", a.setup+"/accountLogin", request{json: obj{
		{"accountCountryCode", country}, {"dsWebAuthToken", token}, {"extended_login", true}, {"trustToken", a.s.get("trust_token")}}})
	if err != nil {
		if refused(err) {
			return fmt.Errorf("%w: the session token was not accepted: %v", ErrLogin, err)
		}
		return err
	}
	d := res.dict()
	if flag(d, "termsUpdateNeeded") {
		return ErrTerms
	}
	a.setData(d)
	if !a.trusted() {
		return ErrTwoFactor
	}
	a.pending, a.boot, a.delivery = false, nil, DeliveryNone
	a.bridge.close()
	a.bridge = nil
	return nil
}

// loadOptions learns how a code can be delivered. It does not request one:
// the user may not be at their device, and each request voids the last code.
func (a *Auth) loadOptions(ctx context.Context) error {
	res, err := a.s.raw(ctx, "GET", a.auth, request{headers: a.headers("text/html")})
	if err != nil {
		return err
	}
	b, err := parseBoot(res.body)
	if err != nil {
		return err
	}
	a.bridge.close()
	a.boot, a.bridge, a.delivery = b, nil, DeliveryNone
	return nil
}

type phone struct {
	payload obj
	mode    string
	hint    string
}

func (a *Auth) phone() *phone {
	if a.boot == nil {
		return nil
	}
	options := append([]dict{a.boot.directPhone, sub(a.boot.phones, "trustedPhoneNumber")}, list(a.boot.phones, "trustedPhoneNumbers")...)
	for _, d := range options {
		if d["id"] == nil {
			continue
		}
		p := &phone{payload: obj{{"id", d["id"]}}, mode: str(d, "pushMode"), hint: str(d, "obfuscatedNumber")}
		if n, ok := d["nonFTEU"].(bool); ok {
			p.payload = append(p.payload, kv{"nonFTEU", n})
		}
		if p.mode == "" {
			p.mode = "sms"
		}
		if p.hint == "" {
			p.hint = str(d, "numberWithDialCode")
		}
		return p
	}
	return nil
}

// RequestCode asks Apple to send a code: a prompt on the user's devices when
// the account supports it, otherwise (or when sms is true) a text message. It
// returns how the code comes and, for SMS, a masked phone number.
func (a *Auth) RequestCode(ctx context.Context, sms bool) (Delivery, string, error) {
	if !a.pending {
		return DeliveryNone, "", errors.New("no verification is pending")
	}
	if a.boot == nil {
		if err := a.loadOptions(ctx); err != nil {
			return DeliveryNone, "", err
		}
	}
	a.bridge.close()
	a.bridge = nil
	if !sms && a.boot.supportsBridge() {
		st, err := a.bridgeStart(ctx)
		if err == nil {
			a.bridge, a.delivery = st, DeliveryDevice
			return a.delivery, "", nil
		}
		if a.phone() == nil || ctx.Err() != nil {
			return DeliveryNone, "", err
		}
	}
	p := a.phone()
	if p == nil {
		return DeliveryNone, "", ErrNoPhone
	}
	if _, err := a.s.do(ctx, "PUT", a.auth+"/verify/phone", request{headers: a.headers("application/json"),
		json: obj{{"phoneNumber", p.payload}, {"mode", "sms"}}}); err != nil {
		return DeliveryNone, "", err
	}
	a.delivery = DeliverySMS
	return a.delivery, p.hint, nil
}

var sixDigits = regexp.MustCompile(`^\d{6}$`)

// SubmitCode checks the code and trusts this computer. False means the code
// was wrong.
func (a *Auth) SubmitCode(ctx context.Context, code string) (bool, error) {
	code = collapse(code)
	if !sixDigits.MatchString(code) {
		return false, nil
	}
	defer a.s.flush()
	var err error
	switch {
	case a.delivery == DeliverySMS:
		p := a.phone()
		_, err = a.s.do(ctx, "POST", a.auth+"/verify/phone/securitycode", request{headers: a.headers("application/json, plain/text"),
			json: obj{{"phoneNumber", p.payload}, {"securityCode", obj{{"code", code}}}, {"mode", p.mode}}})
	case a.bridge != nil && !a.bridge.legacy():
		st := a.bridge
		a.bridge = nil // one attempt per prompt
		ok, err := a.bridgeValidate(ctx, st, code)
		st.close()
		if err != nil || !ok {
			return false, err
		}
	default:
		_, err = a.s.do(ctx, "POST", a.auth+"/verify/trusteddevice/securitycode", request{headers: a.headers("application/json"),
			json: obj{{"securityCode", obj{{"code", code}}}}})
	}
	var api *APIError
	if errors.As(err, &api) && refused(err) {
		return false, nil // Apple's answer to a wrong code
	}
	if err != nil && !errors.Is(err, ErrTwoFactor) {
		return false, err
	}
	if _, err := a.s.do(ctx, "GET", a.auth+"/2sv/trust", request{headers: a.headers(acceptAuth)}); err != nil {
		return false, fmt.Errorf("Apple did not trust this computer: %w", err)
	}
	if err := a.accountLogin(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// SignOut forgets the session on this computer.
func (a *Auth) SignOut() error {
	a.bridge.close()
	a.bridge, a.boot, a.pending = nil, nil, false
	a.mu.Lock()
	a.data, a.pcs = nil, false
	delete(a.params, "dsid")
	a.mu.Unlock()
	id := a.s.get("client_id")
	err := a.s.clear()
	a.s.set("client_id", id)
	return err
}

// driveAccess asks for iCloud Drive web access where the account needs a
// device's consent (Advanced Data Protection). Once per run.
func (a *Auth) driveAccess(ctx context.Context) error {
	a.mu.Lock()
	done := a.pcs
	a.mu.Unlock()
	if done {
		return nil
	}
	call := func(path string, body any) (dict, error) {
		res, err := a.s.do(ctx, "POST", a.setup+path, request{params: a.query(), json: body})
		if err != nil {
			return nil, err
		}
		return res.dict(), nil
	}
	wait := func() error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return nil
		}
	}
	st, err := call("/requestWebAccessState", nil)
	if err != nil {
		return err
	}
	if flag(st, "isICDRSDisabled") {
		consent := func() bool { v, ok := st["isDeviceConsentedForPCS"].(bool); return !ok || v }
		if !consent() {
			if r, err := call("/enableDeviceConsentForPCS", nil); err != nil {
				return err
			} else if !flag(r, "isDeviceConsentNotificationSent") {
				return errors.New("could not ask your devices to allow iCloud Drive access")
			}
			for i := 0; i < 10 && !consent(); i++ {
				if err := wait(); err != nil {
					return err
				}
				if st, err = call("/requestWebAccessState", nil); err != nil {
					return err
				}
			}
		}
		ok := false
		for i := 0; i < 10 && !ok; i++ {
			r, err := call("/requestPCS", obj{{"appName", "iclouddrive"}, {"derivedFromUserAction", i == 0}})
			if err != nil {
				return err
			}
			msg := str(r, "message")
			if str(r, "status") == "success" {
				ok = true
			} else if !slices.Contains([]string{"Requested the device to upload cookies.", "Cookies not available yet on server."}, msg) {
				return fmt.Errorf("iCloud Drive access was refused: %s", msg)
			} else if err := wait(); err != nil {
				return err
			}
		}
		if !ok {
			return errors.New("timed out waiting for one of your devices to allow iCloud Drive access")
		}
	}
	a.mu.Lock()
	a.pcs = true
	a.mu.Unlock()
	return nil
}
