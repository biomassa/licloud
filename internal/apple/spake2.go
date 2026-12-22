package apple

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"

	"filippo.io/nistec"
	"golang.org/x/crypto/scrypt"
)

// Client-side prover for Apple's trusted-device flow: SPAKE2 over P-256 keyed
// by scrypt(code, salt), HMAC confirmations, then AES-GCM decryption of the
// code Apple finally returns. It mirrors the prover in Apple's web client.

var p256Order, _ = new(big.Int).SetString("ffffffff00000000ffffffffffffffffbce6faada7179e84f3b9cac2fc632551", 16)

const (
	spakeM = "02886e2f97ace46e55ba9dd7242579f2993b64e16ef3dcab95afd497333d8fa12f"
	spakeN = "03d8bbd6c639c62937b04d997f38c3770719c629d7014d49a24b4f98baa1292b49"
)

func mustPoint(h string) *nistec.P256Point {
	b, err := hex.DecodeString(h)
	if err != nil {
		panic(err)
	}
	p, err := nistec.NewP256Point().SetBytes(b)
	if err != nil {
		panic(err)
	}
	return p
}

// scalar reduces k and encodes it in the 32 bytes nistec expects.
func scalar(k *big.Int) []byte {
	return new(big.Int).Mod(k, p256Order).FillBytes(make([]byte, 32))
}

func mulPoint(p *nistec.P256Point, k *big.Int) (*nistec.P256Point, error) {
	return nistec.NewP256Point().ScalarMult(p, scalar(k))
}

func mulBase(k *big.Int) (*nistec.P256Point, error) {
	return nistec.NewP256Point().ScalarBaseMult(scalar(k))
}

func addPoint(a, b *nistec.P256Point) *nistec.P256Point { return nistec.NewP256Point().Add(a, b) }

func randomScalar() (*big.Int, error) {
	for {
		k, err := rand.Int(rand.Reader, p256Order)
		if err != nil {
			return nil, err
		}
		if k.Sign() != 0 {
			return k, nil
		}
	}
}

func computeW0W1(code, saltB64 string) (w0, w1 *big.Int, err error) {
	salt, err := base64.StdEncoding.DecodeString(saltB64)
	if err != nil {
		return nil, nil, err
	}
	d, err := scrypt.Key([]byte(code), salt, 16384, 8, 1, 64)
	if err != nil {
		return nil, nil, err
	}
	return new(big.Int).SetBytes(d[:32]), new(big.Int).SetBytes(d[32:]), nil
}

func hmac256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

func hkdf256(ikm []byte, info string, n int) []byte {
	out, err := hkdf.Key(sha256.New, ikm, make([]byte, 32), info, n)
	if err != nil {
		panic(err) // only for absurd lengths
	}
	return out
}

type spakeSecret struct{ confirmClient, confirmServer, sharedKey []byte }

func newSpakeSecret(client, server, z, v *nistec.P256Point, w0 *big.Int) *spakeSecret {
	h := sha256.New()
	for _, part := range [][]byte{
		[]byte("SPAKE2Web"),
		[]byte("com.apple.security.webprover"),
		[]byte("com.apple.security.webverifier"),
		mustPoint(spakeM).Bytes(), mustPoint(spakeN).Bytes(),
		client.Bytes(), server.Bytes(), z.Bytes(), v.Bytes(),
		w0.Bytes(), // minimal encoding, as Apple's worker does
	} {
		var n [8]byte
		binary.LittleEndian.PutUint64(n[:], uint64(len(part)))
		h.Write(n[:])
		h.Write(part)
	}
	digest := h.Sum(nil)
	conf := hkdf256(digest, "ConfirmationKeys", 64)
	return &spakeSecret{conf[:32], conf[32:], hkdf256(digest, "SharedKey", 32)}
}

func verifierKey(sharedKey []byte) []byte { return hkdf256(sharedKey, "webVerifier", 32) }

type prover struct {
	x, w0, w1 *big.Int
	message1  *nistec.P256Point
	secret    *spakeSecret
	key       []byte
}

// newProver starts an exchange. x is for tests; nil draws a random scalar.
func newProver(saltB64, code string, x *big.Int) (*prover, error) {
	w0, w1, err := computeW0W1(code, saltB64)
	if err != nil {
		return nil, err
	}
	if x == nil {
		if x, err = randomScalar(); err != nil {
			return nil, err
		}
	}
	xg, err := mulBase(x)
	if err != nil {
		return nil, err
	}
	wm, err := mulPoint(mustPoint(spakeM), w0)
	if err != nil {
		return nil, err
	}
	return &prover{x: x, w0: w0, w1: w1, message1: addPoint(xg, wm)}, nil
}

// processMessage1 consumes the verifier's share and returns our confirmation.
func (p *prover) processMessage1(server []byte) ([]byte, error) {
	sp, err := nistec.NewP256Point().SetBytes(server) // rejects points off the curve
	if err != nil {
		return nil, err
	}
	if len(server) == 1 {
		return nil, errors.New("server share is the point at infinity")
	}
	minusW0 := new(big.Int).Sub(p256Order, new(big.Int).Mod(p.w0, p256Order))
	wn, err := mulPoint(mustPoint(spakeN), minusW0)
	if err != nil {
		return nil, err
	}
	adjusted := addPoint(sp, wn)
	z, err := mulPoint(adjusted, p.x)
	if err != nil {
		return nil, err
	}
	v, err := mulPoint(adjusted, p.w1)
	if err != nil {
		return nil, err
	}
	p.secret = newSpakeSecret(p.message1, sp, z, v, p.w0)
	return hmac256(p.secret.confirmClient, server), nil
}

// processMessage2 reports whether the verifier's confirmation is right. False
// means the user typed a wrong code.
func (p *prover) processMessage2(confirmation []byte) bool {
	want := hmac256(p.secret.confirmServer, p.message1.Bytes())
	if !hmac.Equal(want, confirmation) {
		return false
	}
	p.key = verifierKey(p.secret.sharedKey)
	return true
}

// decrypt opens Apple's encryptedCode: version(1) | iv(12) | tag(16) | text.
func (p *prover) decrypt(b64 string) (string, error) { return openBridgeCode(p.key, b64) }

func bridgeAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func openBridgeCode(key []byte, b64 string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return "", err
	}
	if len(raw) < 29 || raw[0] != 0 {
		return "", errors.New("malformed bridge payload")
	}
	aead, err := bridgeAEAD(key)
	if err != nil {
		return "", err
	}
	sealed := append(append([]byte{}, raw[29:]...), raw[13:29]...)
	plain, err := aead.Open(nil, raw[1:13], sealed, []byte{0})
	return string(plain), err
}
