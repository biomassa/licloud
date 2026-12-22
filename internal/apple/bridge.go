package apple

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Apple's trusted-device flow, the one that shows a prompt on an iPhone or Mac:
//
//  1. Open a push websocket, authenticated by an ephemeral P-256 key, and
//     receive a push token.
//  2. Post bridge step 0 with that token. Apple shows the prompt and pushes
//     back the SPAKE2 salt.
//  3. When the user types the code, run the prover through steps 2 and 4,
//     decrypt the code Apple returns, and post it to code/validate.
//
// The websocket must stay open between 2 and 3.

const (
	bridgeTimeout = 30 * time.Second
)

type bootContext struct {
	route       string
	devices     bool
	bridge      dict
	phones      dict
	sourceApp   string
	directPhone dict
}

func (b *bootContext) supportsBridge() bool {
	return b.route == "auth/bridge/step" && b.devices && len(b.bridge) > 0
}

var scriptTag = regexp.MustCompile(`(?is)<script\b([^>]*)>(.*?)</script>`)

// parseBoot reads the sign-in options, from JSON or from the HTML page's
// boot_args script.
func parseBoot(body []byte) (*bootContext, error) {
	var d dict
	if decodeJSON(body, &d) == nil && d != nil {
		b := &bootContext{route: str(d, "authInitialRoute"), devices: flag(d, "hasTrustedDevices"),
			bridge: sub(d, "bridgeInitiateData"), phones: sub(d, "phoneNumberVerification"),
			sourceApp: str(d, "sourceAppId"), directPhone: sub(d, "trustedPhoneNumber")}
		if b.phones == nil {
			b.phones = sub(b.bridge, "phoneNumberVerification")
		}
		return b, nil
	}
	for _, m := range scriptTag.FindAllSubmatch(body, -1) {
		if !strings.Contains(string(m[1]), "boot_args") {
			continue
		}
		if err := decodeJSON(m[2], &d); err != nil {
			return nil, fmt.Errorf("%w: malformed sign-in options", ErrPrompt)
		}
		direct := sub(d, "direct")
		two := sub(direct, "twoSV")
		bridge := sub(two, "bridgeInitiateData")
		phones := sub(bridge, "phoneNumberVerification")
		if len(phones) == 0 {
			phones = sub(two, "phoneNumberVerification")
		}
		return &bootContext{route: str(direct, "authInitialRoute"), devices: flag(direct, "hasTrustedDevices"),
			bridge: bridge, phones: phones, sourceApp: str(two, "sourceAppId")}, nil
	}
	return nil, fmt.Errorf("%w: Apple sent no sign-in options", ErrPrompt)
}

type push struct {
	session, next, txn, salt, idms, data, code string
	ak                                         any
	errCode                                    int64
	raw                                        dict
}

func parsePush(raw []byte) (*push, error) {
	var d dict
	// The payload may carry binary before the JSON object.
	for i := 0; i < len(raw); i++ {
		if raw[i] == '{' && decodeJSON(raw[i:], &d) == nil && d != nil {
			break
		}
		d = nil
	}
	if d == nil {
		return nil, errors.New("unreadable push payload")
	}
	p := &push{raw: d, session: str(d, "sessionUUID"), next: str(d, "nextStep"), txn: str(d, "txnid"),
		salt: str(d, "salt"), idms: str(d, "idmsdata"), data: str(d, "data"), code: str(d, "encryptedCode"), ak: d["akdata"]}
	if p.session == "" { // Apple's newer protocol sends flowid instead
		p.session = str(d, "flowid")
	}
	if p.session == "" {
		return nil, errors.New("push payload without a session id")
	}
	p.errCode, _ = num(d, "ec")
	return p, nil
}

type bridgeState struct {
	token, session, topic, app string
	sock                       bridgeSocket
	push                       *push
}

// legacy: Apple routes some challenges to the older verifier.
func (b *bridgeState) legacy() bool { return strings.HasSuffix(b.push.txn, "_W") }

func (b *bridgeState) close() {
	if b != nil && b.sock != nil {
		b.sock.close()
		b.sock = nil
	}
}

type wrongClock struct{ ms int64 }

func (wrongClock) Error() string { return "Apple's push service rejected this computer's clock" }

func (a *Auth) bridgeStart(ctx context.Context) (*bridgeState, error) {
	topic := str(a.boot.bridge, "apnsTopic")
	host := str(a.boot.bridge, "webSocketUrl")
	if strings.Contains(host, "://") {
		if u, err := url.Parse(host); err == nil {
			host = u.Hostname()
		}
	}
	host, _, _ = strings.Cut(host, "/")
	if host == "" {
		host = map[string]string{"prod": "websocket.push.apple.com", "sandbox": "websocket.sandbox.push.apple.com"}[str(a.boot.bridge, "apnsEnvironment")]
	}
	if topic == "" || host == "" {
		return nil, fmt.Errorf("%w: missing push details", ErrPrompt)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	pub, err := key.PublicKey.Bytes()
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	for try := 0; ; try++ {
		st, err := a.bridgeTry(ctx, key, pub, now, host, topic)
		var wc wrongClock
		if try == 0 && errors.As(err, &wc) {
			now = wc.ms
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrPrompt, err)
		}
		return st, nil
	}
}

func (a *Auth) bridgeTry(ctx context.Context, key *ecdsa.PrivateKey, pub []byte, nowMS int64, host, topic string) (st *bridgeState, err error) {
	nonce := make([]byte, 17)
	binary.BigEndian.PutUint64(nonce[1:], uint64(nowMS))
	rand.Read(nonce[9:])
	digest := sha256.Sum256(nonce)
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		return nil, err
	}
	path := hex.EncodeToString(encodeConnection(pub, nonce, sig))
	sock, err := a.dial(ctx, "wss://"+host+"/v2/"+path, a.idmsa)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			sock.close()
		}
	}()
	token, err := waitToken(sock)
	if err != nil {
		return nil, err
	}
	if err = sock.send(encodeWebFilter(topic)); err != nil {
		return nil, err
	}
	st = &bridgeState{token: hex.EncodeToString(token), topic: topic, app: a.boot.sourceApp, sock: sock,
		session: fmt.Sprintf("%s-%d", newUUID(), time.Now().Unix())}
	// Step 0 goes out as soon as the token is there; waiting for a push first
	// makes the flow stall.
	res, err := a.s.raw(ctx, "POST", a.auth+"/bridge/step/0", request{headers: a.bridgeHeaders(st),
		json: obj{{"sessionUUID", st.session}, {"ptkn", st.token}}})
	if err != nil {
		return nil, err
	}
	if !stepOK(res.status) {
		return nil, fmt.Errorf("step 0 failed (HTTP %d)", res.status)
	}
	p, err := waitPush(sock, topic)
	if err != nil {
		return nil, err
	}
	if str(p.raw, "sessionUUID") != "" && p.session != st.session {
		return nil, errors.New("the push belongs to another sign-in")
	}
	st.session, st.push = p.session, p
	return st, nil
}

func stepOK(status int) bool { return status == 200 || status == 204 || status == 409 }

func (a *Auth) bridgeHeaders(st *bridgeState) map[string]string {
	h := a.headers("application/json")
	if st.app != "" {
		h["X-Apple-App-Id"] = st.app
	}
	return h
}

func waitToken(sock bridgeSocket) ([]byte, error) {
	for end := time.Now().Add(bridgeTimeout); time.Now().Before(end); {
		raw, err := sock.read(time.Until(end))
		if err != nil {
			return nil, err
		}
		m, err := decodeServerMessage(raw)
		if err != nil {
			return nil, err
		}
		if m.connection == nil {
			continue
		}
		if m.connection.status == 2 && m.connection.hasServerTime {
			return nil, wrongClock{int64(m.connection.serverSeconds) * 1000}
		}
		if m.connection.status != 0 || m.connection.tokenB64 == "" {
			return nil, fmt.Errorf("push service status %d", m.connection.status)
		}
		return base64.StdEncoding.DecodeString(m.connection.tokenB64)
	}
	return nil, errors.New("timed out")
}

func waitPush(sock bridgeSocket, topic string) (*push, error) {
	hash := sha1.Sum([]byte(topic))
	for end := time.Now().Add(bridgeTimeout); time.Now().Before(end); {
		raw, err := sock.read(time.Until(end))
		if err != nil {
			return nil, err
		}
		m, err := decodeServerMessage(raw)
		if err != nil {
			return nil, err
		}
		if m.subscription != nil && *m.subscription != 0 {
			return nil, fmt.Errorf("push subscription failed (status %d)", *m.subscription)
		}
		if m.push == nil {
			continue
		}
		if err := sock.send(encodeAck(m.push.topic, m.push.id)); err != nil {
			return nil, err
		}
		if t := string(m.push.topic); t != string(hash[:]) && t != topic {
			continue
		}
		return parsePush(m.push.payload)
	}
	return nil, errors.New("timed out")
}

// bridgeValidate proves knowledge of the code. False means a wrong code.
func (a *Auth) bridgeValidate(ctx context.Context, st *bridgeState, code string) (bool, error) {
	if st.sock == nil || st.push.next != "2" || st.push.salt == "" {
		return false, errors.New("the trusted-device prompt is no longer active; ask for a new code")
	}
	p, err := newProver(st.push.salt, code, nil)
	if err != nil {
		return false, err
	}
	if err := a.bridgeStep(ctx, st, "2", base64.StdEncoding.EncodeToString(p.message1.Bytes())); err != nil {
		return false, err
	}
	next, err := a.bridgeNext(st)
	if err != nil {
		return false, err
	}
	bad := errors.New("unexpected answer from Apple during verification")
	both, err := base64.StdEncoding.DecodeString(next.data)
	m1, m2, ok := strings.Cut(string(both), "_")
	if err != nil || !ok || next.next != "4" {
		return false, bad
	}
	share, err1 := base64.StdEncoding.DecodeString(m1)
	conf, err2 := base64.StdEncoding.DecodeString(m2)
	if err1 != nil || err2 != nil {
		return false, bad
	}
	mine, err := p.processMessage1(share)
	if err != nil {
		return false, bad
	}
	if !p.processMessage2(conf) {
		return false, nil
	}
	if err := a.bridgeStep(ctx, st, "4", base64.StdEncoding.EncodeToString(mine)); err != nil {
		return false, err
	}
	last, err := a.bridgeNext(st)
	if err != nil {
		return false, err
	}
	if last.next != "4" && last.next != "6" || last.code == "" {
		return false, bad
	}
	final, err := p.decrypt(last.code)
	if err != nil {
		return false, bad
	}
	res, err := a.s.raw(ctx, "POST", a.auth+"/bridge/code/validate", request{headers: a.bridgeHeaders(st),
		json: obj{{"sessionUUID", st.session}, {"code", final}}})
	if err != nil {
		return false, err
	}
	if !stepOK(res.status) && res.status != 412 {
		return false, fmt.Errorf("Apple did not accept the verification (HTTP %d)", res.status)
	}
	if err := a.bridgeStep(ctx, st, last.next, base64.StdEncoding.EncodeToString([]byte("done"))); err != nil {
		return false, err
	}
	return res.status != 412, nil
}

func (a *Auth) bridgeNext(st *bridgeState) (*push, error) {
	p, err := waitPush(st.sock, st.topic)
	if err != nil {
		return nil, err
	}
	if p.session != st.session || p.errCode != 0 {
		return nil, fmt.Errorf("Apple reported a verification error (%d)", p.errCode)
	}
	st.push = p
	return p, nil
}

func (a *Auth) bridgeStep(ctx context.Context, st *bridgeState, step, data string) error {
	body := obj{{"sessionUUID", st.session}, {"data", data}, {"ptkn", st.token}, {"nextStep", json.Number(step)}}
	if st.push.idms != "" {
		body = append(body, kv{"idmsdata", st.push.idms})
	}
	if ak := st.push.ak; ak != nil {
		if m, ok := ak.(dict); ok { // JavaScript's JSON.stringify of the object
			b, err := json.Marshal(m)
			if err != nil {
				return err
			}
			ak = string(b)
		}
		body = append(body, kv{"akdata", ak})
	}
	res, err := a.s.raw(ctx, "POST", a.auth+"/bridge/step/"+step, request{headers: a.bridgeHeaders(st), json: body})
	if err != nil {
		return err
	}
	if !stepOK(res.status) {
		return fmt.Errorf("verification step %s failed (HTTP %d)", step, res.status)
	}
	return nil
}
