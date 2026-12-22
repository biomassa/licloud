// Package apple talks to Apple's private sign-in and iCloud Drive web APIs.
//
// It is a Go port of the client in biomassa/obsidian-icloud-drive-sync, which
// itself derives from pyicloud (see LICENSE.pyicloud).
package apple

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
)

// Apple's SRP-6a variant for idmsa. Each detail changes the result, and the
// server only ever says "wrong password":
//
//   - k and u hash their inputs left-padded to the width of N (RFC 5054).
//   - x omits the username: x = H(salt | H(":" | P)), where P is PBKDF2 of the
//     password's SHA-256 digest.
//   - M1 and M2 hash A and B unpadded, and M1 includes H(username).
//
// Known divergence from pysrp's OpenSSL backend: that one drops a leading zero
// byte of the salt. This hashes the raw salt, as RFC 5054 does.
const srpNHex = "AC6BDB41324A9A9BF166DE5E1389582FAF72B6651987EE07FC3192943DB56050A37329CBB4A099ED8193E0757767A13DD52312AB4B03310DCD7F48A9DA04FD50E8083969EDB767B0CF6095179A163AB3661A05FBD5FAAAE82918A9962F0B93B855F97993EC975EEAA80D740ADBF4FF747359D041D5C33EA71D281E446B14773BCA97B43A23FB801676BD207A436C6481F1D2B9078717461A5B9D32E688F87748544523B524B0D57D5EA77A2775D2ECFA032CFBDBF52FB3786160279004E57AE6AF874E7303CE53299CCC041C7BC308D82A5698F3A8D0C38271AE35F8E9DBFBB694B5C803D89F7AE435DE236D525F54759B65E372FCD68EF20FA7111F9E4AFF73"

const srpWidth = 256

var (
	srpN, _ = new(big.Int).SetString(srpNHex, 16)
	srpG    = big.NewInt(2)
	srpK    = new(big.Int).SetBytes(hash256(srpN.Bytes(), pad(srpG)))
)

var srpProtocols = []any{"s2k", "s2k_fo"}

func hash256(parts ...[]byte) []byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func pad(n *big.Int) []byte { return n.FillBytes(make([]byte, srpWidth)) }

// derivePassword is the value Apple treats as "the password" in SRP. s2k uses
// the raw SHA-256 digest; s2k_fo uses its lowercase hex text.
func derivePassword(password string, salt []byte, iterations int, protocol string) ([]byte, error) {
	digest := sha256.Sum256([]byte(password))
	input := string(digest[:])
	if protocol == "s2k_fo" {
		input = hex.EncodeToString(digest[:])
	}
	return pbkdf2.Key(sha256.New, input, salt, iterations, 32)
}

type srpChallenge struct {
	salt, B    []byte
	iterations int
	protocol   string
}

type srpProof struct {
	M1, M2  []byte
	u, x, s *big.Int
	k       []byte
}

type srpClient struct {
	account string
	a, A    *big.Int
}

// newSRPClient draws a 32-byte ephemeral with the top bit set, as pysrp does.
// Tests may pass a fixed one.
func newSRPClient(account string, ephemeral []byte) (*srpClient, error) {
	if ephemeral == nil {
		ephemeral = make([]byte, 32)
		if _, err := rand.Read(ephemeral); err != nil {
			return nil, err
		}
		ephemeral[0] |= 0x80
	}
	a := new(big.Int).SetBytes(ephemeral)
	return &srpClient{account: account, a: a, A: new(big.Int).Exp(srpG, a, srpN)}, nil
}

func (c *srpClient) process(password string, ch srpChallenge) (*srpProof, error) {
	if ch.protocol != "s2k" && ch.protocol != "s2k_fo" {
		return nil, fmt.Errorf("unsupported SRP protocol: %q", ch.protocol)
	}
	// Apple uses about 20000 iterations. A tiny count would hand a hostile
	// server a cheap password guess; a huge one would hang the sign-in.
	if ch.iterations < 1000 || ch.iterations > 10_000_000 {
		return nil, fmt.Errorf("SRP iteration count out of range: %d", ch.iterations)
	}
	B := new(big.Int).SetBytes(ch.B)
	if new(big.Int).Mod(B, srpN).Sign() == 0 {
		return nil, errors.New("SRP safety check failed: B mod N is zero")
	}
	if B.BitLen() > srpWidth*8 {
		return nil, errors.New("SRP safety check failed: B is too large")
	}
	u := new(big.Int).SetBytes(hash256(pad(c.A), pad(B)))
	if u.Sign() == 0 {
		return nil, errors.New("SRP safety check failed: u is zero")
	}
	p, err := derivePassword(password, ch.salt, ch.iterations, ch.protocol)
	if err != nil {
		return nil, err
	}
	x := new(big.Int).SetBytes(hash256(ch.salt, hash256([]byte(":"), p)))
	v := new(big.Int).Exp(srpG, x, srpN)
	base := new(big.Int).Sub(B, new(big.Int).Mul(srpK, v))
	base.Mod(base, srpN)
	exp := new(big.Int).Add(c.a, new(big.Int).Mul(u, x))
	S := new(big.Int).Exp(base, exp, srpN)
	K := hash256(S.Bytes())

	hN, hg := hash256(srpN.Bytes()), hash256(pad(srpG))
	for i := range hN {
		hN[i] ^= hg[i]
	}
	M1 := hash256(hN, hash256([]byte(c.account)), ch.salt, c.A.Bytes(), B.Bytes(), K)
	M2 := hash256(c.A.Bytes(), M1, K)
	return &srpProof{M1: M1, M2: M2, u: u, x: x, s: S, k: K}, nil
}
