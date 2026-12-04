package webui

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"math/big"

	"github.com/1Password/srp"
)

// The code copy is authenticated with a password-authenticated key exchange: SRP-6a
// (RFC 5054, its 3072-bit group, SHA-256), through github.com/1Password/srp.
//
// Why a PAKE. The access code has 40 bits. Whatever this deck sends that was
// computed from the code with ordinary hashing, HMAC or a plain Diffie-Hellman
// exchange lets the other end try every code against it at leisure, and the other
// end may be a unit that only pretends to be the source deck. With SRP the receiving
// deck sends g^a, which says nothing about the code, and a proof made with the
// session key. A unit that does not know the code committed to at most one guess in
// the value it sent first, so that proof confirms or rules out that one guess and
// tells it nothing about any other code: one guess per attempt the DJ starts on the
// receiving deck, none offline. A unit pretending to be the receiving deck gets the
// same, one guess per challenge, and the source deck's lockout counts each of them.
//
// The Go standard library has no PAKE; its only non-deprecated elliptic-curve and
// finite-field interfaces are plain key agreement and signatures.
//
// The source deck keeps the SRP verifier in memory only, made once per access code
// with a random salt. Nothing that is derived from the code is stored or sent.

const (
	deckShareProtocol    = 3
	deckShareSRPGroupID  = srp.RFC5054Group3072
	deckShareSRPBytes    = 384 // one group element: 3072 bits
	deckShareSaltBytes   = 32
	deckShareKeyLabel    = "enginex-deck-share-v3"
	deckShareSRPXLabel   = "enginex-deck-share-v3 srp-x"
	deckShareClientLabel = "enginex-deck-share-v3-client-auth"
	deckShareServerLabel = "enginex-deck-share-v3-server-auth"
	deckShareBundleLabel = "enginex-deck-share-v3-bundle-aead"
	deckShareGrantLabel  = "enginex-deck-share-v3-grant-token"
)

var errDeckSharePAKE = errors.New("deck share key exchange failed")

func deckShareSRPGroup() *srp.Group { return srp.KnownGroups[deckShareSRPGroupID] }

// deckShareSRPX is SRP's private value x for a code and a salt. No slow hash: x and
// the verifier made from it never leave memory, and the exchange gives nobody an
// offline test of a guess, so stretching would only cost the deck's CPU.
func deckShareSRPX(normCode string, salt []byte) (*big.Int, error) {
	if normCode == "" || len(salt) != deckShareSaltBytes {
		return nil, errDeckSharePAKE
	}
	b, err := hkdf.Key(sha256.New, []byte(normCode), salt, deckShareSRPXLabel, 32)
	if err != nil {
		return nil, errDeckSharePAKE
	}
	return new(big.Int).SetBytes(b), nil
}

// deckShareElement is a group element as it goes on the wire and into the
// transcript: fixed length, big-endian.
func deckShareElement(v *big.Int) ([]byte, error) {
	if v == nil || v.Sign() <= 0 || v.BitLen() > deckShareSRPBytes*8 {
		return nil, errDeckSharePAKE
	}
	return v.FillBytes(make([]byte, deckShareSRPBytes)), nil
}

type deckShareVerifier struct {
	code string
	salt []byte
	v    *big.Int
}

// deckShareSourceVerifier is the source deck's SRP salt and verifier for its current
// access code, made on first use and again when the code changes.
func (s *Server) deckShareSourceVerifier() ([]byte, *big.Int, error) {
	code := normalizeAccessCode(s.cfg.AccessToken)
	if code == "" {
		return nil, nil, errDeckSharePAKE
	}
	s.shareMu.Lock()
	defer s.shareMu.Unlock()
	if cur := s.shareVerifier; cur != nil && subtle.ConstantTimeCompare([]byte(cur.code), []byte(code)) == 1 {
		return cur.salt, cur.v, nil
	}
	salt := make([]byte, deckShareSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return nil, nil, errDeckSharePAKE
	}
	x, err := deckShareSRPX(code, salt)
	if err != nil {
		return nil, nil, err
	}
	enroll := srp.NewSRPClient(deckShareSRPGroup(), x, nil)
	if enroll == nil {
		return nil, nil, errDeckSharePAKE
	}
	v, err := enroll.Verifier()
	if err != nil || v == nil || v.Sign() <= 0 {
		return nil, nil, errDeckSharePAKE
	}
	s.shareVerifier = &deckShareVerifier{code: code, salt: salt, v: v}
	return salt, v, nil
}

// deckShareSourceHello starts the source deck's side of one exchange: its SRP state
// and the public value to send.
func (s *Server) deckShareSourceHello() (state *srp.SRP, salt, serverPub []byte, err error) {
	salt, v, err := s.deckShareSourceVerifier()
	if err != nil {
		return nil, nil, nil, err
	}
	state = srp.NewSRPServer(deckShareSRPGroup(), v, nil)
	if state == nil {
		return nil, nil, nil, errDeckSharePAKE
	}
	serverPub, err = deckShareElement(state.EphemeralPublic())
	if err != nil {
		return nil, nil, nil, err
	}
	return state, salt, serverPub, nil
}

// deckShareSourceKeys finishes the source deck's side with the receiving deck's
// public value. An error is a failed attempt: RFC 5054 requires a public value that
// is 0 modulo N to be treated as one.
func deckShareSourceKeys(state *srp.SRP, challengeID string, salt, clientPub, serverPub []byte) (deckShareSessionKeys, error) {
	if state == nil || len(clientPub) != deckShareSRPBytes {
		return deckShareSessionKeys{}, errDeckSharePAKE
	}
	if err := state.SetOthersPublic(new(big.Int).SetBytes(clientPub)); err != nil {
		return deckShareSessionKeys{}, errDeckSharePAKE
	}
	key, err := state.Key()
	if err != nil || len(key) == 0 {
		return deckShareSessionKeys{}, errDeckSharePAKE
	}
	return deriveDeckShareKeys(key, challengeID, salt, clientPub, serverPub)
}

// deckShareReceiverKeys is the receiving deck's side of one exchange: from the code
// the DJ typed and the source deck's salt and public value to this deck's public
// value and the session keys.
func deckShareReceiverKeys(normCode, challengeID string, salt, serverPub []byte) (clientPub []byte, keys deckShareSessionKeys, err error) {
	if len(serverPub) != deckShareSRPBytes {
		return nil, deckShareSessionKeys{}, errDeckSharePAKE
	}
	x, err := deckShareSRPX(normCode, salt)
	if err != nil {
		return nil, deckShareSessionKeys{}, err
	}
	state := srp.NewSRPClient(deckShareSRPGroup(), x, nil)
	if state == nil {
		return nil, deckShareSessionKeys{}, errDeckSharePAKE
	}
	if err := state.SetOthersPublic(new(big.Int).SetBytes(serverPub)); err != nil {
		return nil, deckShareSessionKeys{}, errDeckSharePAKE
	}
	clientPub, err = deckShareElement(state.EphemeralPublic())
	if err != nil {
		return nil, deckShareSessionKeys{}, err
	}
	key, err := state.Key()
	if err != nil || len(key) == 0 {
		return nil, deckShareSessionKeys{}, errDeckSharePAKE
	}
	keys, err = deriveDeckShareKeys(key, challengeID, salt, clientPub, serverPub)
	return clientPub, keys, err
}

type deckShareSessionKeys struct {
	transcript    []byte
	clientAuthKey []byte
	serverAuthKey []byte
	bundleEncKey  []byte
	grantAuthKey  []byte
}

// deriveDeckShareKeys turns the SRP session key into the keys of one copy: the two
// proofs, the bundle's AES-256-GCM key and the transfer bearer, each bound to the
// whole exchange.
func deriveDeckShareKeys(sessionKey []byte, challengeID string, salt, clientPub, serverPub []byte) (deckShareSessionKeys, error) {
	if len(sessionKey) == 0 || challengeID == "" || len(salt) != deckShareSaltBytes || len(clientPub) != deckShareSRPBytes || len(serverPub) != deckShareSRPBytes {
		return deckShareSessionKeys{}, errDeckSharePAKE
	}
	th := sha256.New()
	th.Write([]byte(deckShareKeyLabel + "\x00"))
	th.Write([]byte(challengeID))
	th.Write([]byte{0})
	th.Write(salt)
	th.Write(clientPub)
	th.Write(serverPub)
	keys := deckShareSessionKeys{transcript: th.Sum(nil)}
	for _, k := range []struct {
		label string
		out   *[]byte
	}{
		{deckShareClientLabel, &keys.clientAuthKey},
		{deckShareServerLabel, &keys.serverAuthKey},
		{deckShareBundleLabel, &keys.bundleEncKey},
		{deckShareGrantLabel, &keys.grantAuthKey},
	} {
		b, err := hkdf.Key(sha256.New, sessionKey, keys.transcript, k.label, 32)
		if err != nil {
			return deckShareSessionKeys{}, errDeckSharePAKE
		}
		*k.out = b
	}
	return keys, nil
}

func (k deckShareSessionKeys) hmacWith(key []byte, label, token string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(k.transcript)
	mac.Write([]byte("|"))
	mac.Write([]byte(label))
	mac.Write([]byte("|"))
	mac.Write([]byte(token))
	return mac.Sum(nil)
}

func (k deckShareSessionKeys) clientProof(token string) []byte {
	return k.hmacWith(k.clientAuthKey, "client", token)
}

func (k deckShareSessionKeys) serverProof(token string) []byte {
	return k.hmacWith(k.serverAuthKey, "server", token)
}

func (k deckShareSessionKeys) transferBearer(token string) string {
	return hex.EncodeToString(k.hmacWith(k.grantAuthKey, "transfer", token))
}

func (k deckShareSessionKeys) bundleAAD(token string) []byte {
	aad := make([]byte, 0, len(k.transcript)+len("|bundle|")+len(token))
	aad = append(aad, k.transcript...)
	aad = append(aad, []byte("|bundle|")...)
	aad = append(aad, token...)
	return aad
}
