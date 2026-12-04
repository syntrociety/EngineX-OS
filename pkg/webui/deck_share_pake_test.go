package webui

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/1Password/srp"
)

// srpVerifierFor is the SRP verifier of a code under a salt.
func srpVerifierFor(t *testing.T, code string, salt []byte) *big.Int {
	t.Helper()
	x, err := deckShareSRPX(normalizeAccessCode(code), salt)
	if err != nil {
		t.Fatal(err)
	}
	v, err := srp.NewSRPClient(deckShareSRPGroup(), x, nil).Verifier()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// srpStateWithVerifier is the SRP state in blob with v as its verifier: the same
// secret and the same public value, already sent, and another verifier. This is the
// computation open to a unit that sent its public value for one guess of the code
// and afterwards wants to try another.
func srpStateWithVerifier(t *testing.T, blob []byte, v *big.Int) *srp.SRP {
	t.Helper()
	dec := gob.NewDecoder(bytes.NewReader(blob))
	var out bytes.Buffer
	enc := gob.NewEncoder(&out)
	pass := func(value any) {
		t.Helper()
		if err := dec.Decode(value); err != nil {
			t.Fatal(err)
		}
	}
	put := func(value any) {
		t.Helper()
		if err := enc.Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	// The order of srp.SRP.MarshalBinary: the group; the secret, A, B, x, v, u, k and
	// the premaster key; the key; a flag pair, a third flag and two byte strings.
	var group *srp.Group
	pass(&group)
	put(group)
	for i := 0; i < 8; i++ {
		var n *big.Int
		pass(&n)
		if i == 4 {
			n = v
		}
		put(n)
	}
	var key, m, cProof []byte
	var isServer, badState, isServerProved bool
	pass(&key)
	put(key)
	pass(&isServer)
	put(isServer)
	pass(&badState)
	put(badState)
	pass(&isServerProved)
	put(isServerProved)
	pass(&m)
	put(m)
	pass(&cProof)
	put(cProof)
	if !isServer {
		t.Fatal("not the source side's state")
	}
	state := &srp.SRP{}
	if err := state.UnmarshalBinary(out.Bytes()); err != nil {
		t.Fatal(err)
	}
	return state
}

// A unit pretends to be the source deck without knowing the code. It can put one
// guess into the public value it sends, and the proof the receiving deck answers
// with tells it whether that one guess is right. It tells it nothing else: with the
// right code among the candidates it tries afterwards, none of them, the right code
// included, reproduces the proof. The receiving deck then refuses the unit, because
// the unit cannot prove it knows the code, and has written nothing.
func TestDeckSharePAKEImpersonatorTestsOneGuess(t *testing.T) {
	const realCode = "TEST-CODE" // what the DJ types on the receiving deck
	for _, tc := range []struct {
		name, committed string
		confirms        bool
	}{
		{"a wrong guess is ruled out and nothing else is learnt", "AAAA-AAAA", false},
		{"the committed guess is the code", realCode, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			salt := bytes.Repeat([]byte{0}, deckShareSaltBytes)
			if _, err := rand.Read(salt); err != nil {
				t.Fatal(err)
			}
			impostor := srp.NewSRPServer(deckShareSRPGroup(), srpVerifierFor(t, tc.committed, salt), nil)
			serverPub, err := deckShareElement(impostor.EphemeralPublic())
			if err != nil {
				t.Fatal(err)
			}
			blob, err := impostor.MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}
			challengeID := strings.Repeat("7c", 16)

			var mu sync.Mutex
			var hello []byte
			var answer map[string]string
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/peer/decks":
					w.Header().Set("X-EngineX-Peer", "1")
					_, _ = w.Write([]byte(`{"decks":[]}`))
				case "/peer/deck-share/challenge":
					mu.Lock()
					hello = body
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{
						"version":     deckShareProtocol,
						"challengeId": challengeID,
						"salt":        base64.StdEncoding.EncodeToString(salt),
						"serverPub":   base64.StdEncoding.EncodeToString(serverPub),
						"board":       "JP07",
					})
				case "/peer/deck-share/request":
					mu.Lock()
					_ = json.Unmarshal(body, &answer)
					mu.Unlock()
					// It cannot give the source deck's proof: it does not have the key.
					_, _ = w.Write([]byte(`{"ok":true,"serverProof":"` + strings.Repeat("00", 32) + `"}`))
				default:
					t.Errorf("the receiving deck went on to %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer fake.Close()

			b := peReceiver(t, nil, fake.URL)
			if code, _, body := pePull(t, b); code == http.StatusOK {
				t.Fatalf("the receiving deck accepted a unit that did not prove it knows the code: %s", body)
			}
			if _, err := os.Stat(b.deckShareUndoPath()); !os.IsNotExist(err) {
				t.Fatalf("a refused pull left a journal (%v)", err)
			}
			if _, err := os.Stat(b.deezerOwnerPath()); !os.IsNotExist(err) {
				t.Fatalf("a refused pull wrote a login (%v)", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if strings.TrimSpace(string(hello)) != `{"version":3}` {
				t.Fatalf("the first request carries more than the protocol version: %s", hello)
			}
			if answer == nil {
				t.Fatal("the receiving deck never answered the exchange")
			}
			clientPub, err := base64.StdEncoding.DecodeString(answer["clientPub"])
			if err != nil || len(clientPub) != deckShareSRPBytes {
				t.Fatalf("clientPub: %d bytes, %v", len(clientPub), err)
			}
			reproduces := func(candidate string) bool {
				state := srpStateWithVerifier(t, blob, srpVerifierFor(t, candidate, salt))
				keys, err := deckShareSourceKeys(state, challengeID, salt, clientPub, serverPub)
				if err != nil {
					t.Fatal(err)
				}
				return hex.EncodeToString(keys.clientProof(answer["token"])) == answer["clientProof"]
			}
			if got := reproduces(tc.committed); got != tc.confirms {
				t.Fatalf("the committed guess %q reproduces the proof: %v, want %v", tc.committed, got, tc.confirms)
			}
			for _, candidate := range []string{"ZZZZ-9999", "TEST-CODF", realCode, "QQQQ-QQQQ"} {
				if candidate == tc.committed {
					continue
				}
				if reproduces(candidate) {
					t.Fatalf("after committing to %q the unit confirmed %q offline", tc.committed, candidate)
				}
			}
		})
	}
}

// The arithmetic of one whole exchange, both decks' sides: what a code copy costs in
// CPU on top of the network. Run it with GOARCH=arm for the 32-bit figure.
func BenchmarkDeckSharePAKEExchange(b *testing.B) {
	s := New(Config{AccessToken: "TEST-CODE"}, nil)
	defer s.Close()
	for i := 0; i < b.N; i++ {
		state, salt, serverPub, err := s.deckShareSourceHello()
		if err != nil {
			b.Fatal(err)
		}
		clientPub, keys, err := deckShareReceiverKeys("TESTCODE", "00", salt, serverPub)
		if err != nil {
			b.Fatal(err)
		}
		got, err := deckShareSourceKeys(state, "00", salt, clientPub, serverPub)
		if err != nil || !bytes.Equal(got.clientProof("t"), keys.clientProof("t")) {
			b.Fatalf("the two sides disagree: %v", err)
		}
	}
}

// The source deck: one challenge is one guess. A public value SRP forbids and a
// challenge used twice are refused, and each failed exchange counts towards the
// lockout.
func TestDeckSharePAKESourceCountsEveryFailedExchange(t *testing.T) {
	a, _ := copyTestServer(t)
	addTestVerifiedLANPeer(t, a, "192.168.100.0/24", "192.168.100.40")
	const remote = "192.168.100.40:1234"
	challenge := func() (string, []byte, []byte) {
		t.Helper()
		w := copyTestRequest(a, http.MethodPost, "/peer/deck-share/challenge", `{"version":3}`, remote, "")
		if w.Code != http.StatusOK {
			t.Fatalf("challenge: %d %s", w.Code, w.Body.String())
		}
		var out struct {
			ChallengeID, Salt, ServerPub string
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		salt, _ := base64.StdEncoding.DecodeString(out.Salt)
		pub, _ := base64.StdEncoding.DecodeString(out.ServerPub)
		if strings.Contains(w.Body.String(), "TEST") || len(salt) != deckShareSaltBytes || len(pub) != deckShareSRPBytes {
			t.Fatalf("challenge reply: %s", w.Body.String())
		}
		return out.ChallengeID, salt, pub
	}
	request := func(id string, clientPub []byte, proof string) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]string{
			"challengeId": id, "token": strings.Repeat("ab", 16),
			"clientPub": base64.StdEncoding.EncodeToString(clientPub), "clientProof": proof,
		})
		return copyTestRequest(a, http.MethodPost, "/peer/deck-share/request", string(body), remote, "")
	}

	// The salt is the same from one challenge to the next (one verifier per code),
	// the public value never.
	id1, salt1, pub1 := challenge()
	id2, salt2, pub2 := challenge()
	if !bytes.Equal(salt1, salt2) || bytes.Equal(pub1, pub2) || id1 == id2 {
		t.Fatal("two challenges: want the same salt, different public values and IDs")
	}

	// A = 0 and A = N: RFC 5054 says to treat them as a failed authentication.
	zero := bytes.Repeat([]byte{0}, deckShareSRPBytes)
	if w := request(id1, zero, strings.Repeat("00", 32)); w.Code != http.StatusUnauthorized {
		t.Fatalf("A = 0: %d %s, want 401", w.Code, w.Body.String())
	}
	n := deckShareSRPGroup().N().FillBytes(bytes.Repeat([]byte{0}, deckShareSRPBytes))
	if w := request(id2, n, strings.Repeat("00", 32)); w.Code != http.StatusUnauthorized {
		t.Fatalf("A = N: %d %s, want 401", w.Code, w.Body.String())
	}

	// The right code, then the same challenge again.
	id3, salt3, pub3 := challenge()
	clientPub, keys, err := deckShareReceiverKeys(normalizeAccessCode("TEST-CODE"), id3, salt3, pub3)
	if err != nil {
		t.Fatal(err)
	}
	proof := hex.EncodeToString(keys.clientProof(strings.Repeat("ab", 16)))
	if w := request(id3, clientPub, proof); w.Code != http.StatusOK {
		t.Fatalf("the right code: %d %s", w.Code, w.Body.String())
	}
	if w := request(id3, clientPub, proof); w.Code != http.StatusUnauthorized {
		t.Fatalf("a challenge used twice: %d %s, want 401", w.Code, w.Body.String())
	}

	// The right code cleared the count. Five failed exchanges in a row lock the peer
	// out: the fifth is answered 429, and so is the next challenge.
	for i := 1; i <= 5; i++ {
		id, _, _ := challenge()
		want := http.StatusUnauthorized
		if i == 5 {
			want = http.StatusTooManyRequests
		}
		// A proof made for another challenge: wrong for this one.
		if w := request(id, clientPub, proof); w.Code != want {
			t.Fatalf("failed exchange %d: %d %s, want %d", i, w.Code, w.Body.String(), want)
		}
	}
	if w := copyTestRequest(a, http.MethodPost, "/peer/deck-share/challenge", `{"version":3}`, remote, ""); w.Code != http.StatusTooManyRequests {
		t.Fatalf("after five failed exchanges: %d %s, want 429", w.Code, w.Body.String())
	}
}
