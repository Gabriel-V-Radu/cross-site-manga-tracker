package mangafire

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// liveSealedAnswer is the body /api/v2/titles?keyword=solo+leveling&limit=1
// answered with on 2026-12-21, from the build signer_bundle.js was captured
// from (window.__build "a41e8de08a6a3e59891ed462bf05aa2a"): the nonce, then
// AES-GCM over raw deflate.
const liveSealedAnswer = "SAwuarGL3YeDL8PBbUnv/n693OoxDY0jUJBRUg2DY0kH6mkWzG8ChPIvSszb9CN/bKlmpAxURz4z3BNphz1iaZCHsf0LL2p1V6t1zzzROw/GKligSibUGXWlXmIgLr5zaMKp54TIhvzzc6qR3wGbcGPy78CNOnlWuDo0RUMCK6KHJSYHQ0k3kfCEghqmhgdvtBOTHk4+4RoVpYpcdpavUbQhJBeasA5x2d7sU/CYQed5UvXGddJuTIefTpsOM5/qEWOxORIq2Alh0SZFV+sTPn3rcM40Vysu6ky9m0xkR6rdsqnosrtC9zfoL/ZnA8Eh28NHqLNI/PkNocxu7bYZl59xmaDE35cV0G/ckTBmwS8/44EBc49WgHMaAc6z/BKBFEfuRYslJi56d/m74juCGc7rYoo10Xw6J7aSvEkkaApm"

// TestBundleReadsTheSitesKeys pins the vendored bundle against the live site:
// it must hand back the key ID the site's tokens named and the keys that
// opened the site's real answer. When signer_bundle.js is refreshed, recapture
// the answer, the ID and the fingerprint from the same build (see
// signer_bundle.README.md).
func TestBundleReadsTheSitesKeys(t *testing.T) {
	keys, err := readAPIKeys()
	if err != nil {
		t.Fatalf("read keys: %v", err)
	}
	if keys.id != "3kz" {
		t.Fatalf("key id = %q, want 3kz", keys.id)
	}
	if got := fingerprint(keys.sign); got != "95b07b4c99002943" {
		t.Fatalf("signing key fingerprint = %s", got)
	}

	sealed, err := base64.StdEncoding.DecodeString(liveSealedAnswer)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := keys.open(sealed)
	if err != nil {
		t.Fatalf("the keys must open the site's own answer: %v", err)
	}
	if !bytes.HasPrefix(plain, []byte(`{"data":[`)) || !bytes.Contains(plain, []byte(`"Solo Leveling"`)) {
		t.Fatalf("opened answer is not the search it was: %.200s", plain)
	}
}

func fingerprint(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:8])
}

// The token's format, pinned: key ID, the ten-minute step in base 36, and the
// first 12 bytes of HMAC-SHA256 over step "\n" path-and-query, base64url
// without padding. The live site accepted tokens built this way on
// 2026-12-17 (detail, chapters, search and the feed all answered 200).
func TestTokenFormat(t *testing.T) {
	keys := mustTestKeys("tst", 0x11, 0x22)
	at := time.Unix(1797465600, 0) // 2026-12-17T00:00:00Z

	token := keys.token("/api/v2/titles/dkw/chapters?language=en&page=1", at)
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != "tst" {
		t.Fatalf("token %q is not id.step.mac", token)
	}
	if want := strconv.FormatInt(1797465600/600, 36); parts[1] != want {
		t.Fatalf("step %q, want %q", parts[1], want)
	}
	if len(parts[2]) != 16 || strings.ContainsAny(parts[2], "+/=") {
		t.Fatalf("mac %q is not 12 bytes of unpadded base64url", parts[2])
	}
	if token != "tst.1s7k0.xSFXUpS7Zgm3WWYs" {
		t.Fatalf("token = %q", token)
	}

	// The same step signs alike; another step, path or query does not.
	if again := keys.token("/api/v2/titles/dkw/chapters?language=en&page=1", at.Add(599*time.Second)); again != token {
		t.Fatalf("the same step signed differently: %q vs %q", again, token)
	}
	for _, other := range []string{
		keys.token("/api/v2/titles/dkw/chapters?language=en&page=1", at.Add(600*time.Second)),
		keys.token("/api/v2/titles/dkw/chapters?language=en&page=2", at),
		keys.token("/api/v2/titles/dkx/chapters?language=en&page=1", at),
	} {
		if other == token {
			t.Fatalf("a different request signed the same: %q", other)
		}
	}
}

func TestOpenRoundTripAndTamper(t *testing.T) {
	keys := mustTestKeys("tst", 0x11, 0x22)
	plain := []byte(`{"data":{"id":"dkw","title":"One Piece"}}`)
	sealed := sealForTest(t, keys, plain)

	opened, err := keys.open(sealed)
	if err != nil || !bytes.Equal(opened, plain) {
		t.Fatalf("open = %q, %v; want the plaintext", opened, err)
	}

	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-1] ^= 1
	for name, body := range map[string][]byte{
		"tampered":   tampered,
		"truncated":  sealed[:20],
		"empty":      nil,
		"other keys": sealForTest(t, mustTestKeys("tst", 0x11, 0x33), plain),
		"plain json": plain,
	} {
		if _, err := keys.open(body); !errors.Is(err, errSealedBody) {
			t.Fatalf("%s: open = %v, want errSealedBody", name, err)
		}
	}
}

func TestNewAPIKeysRefusesUnusableKeys(t *testing.T) {
	good := bytes.Repeat([]byte{1}, apiKeyBytes)
	for name, build := range map[string]func() (*apiKeys, error){
		"no id":          func() (*apiKeys, error) { return newAPIKeys(" ", good, good) },
		"id with a dot":  func() (*apiKeys, error) { return newAPIKeys("u.tl", good, good) },
		"id with an amp": func() (*apiKeys, error) { return newAPIKeys("u&tl", good, good) },
		"short sign key": func() (*apiKeys, error) { return newAPIKeys("utl", good[:16], good) },
		"no open key":    func() (*apiKeys, error) { return newAPIKeys("utl", good, nil) },
	} {
		if _, err := build(); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}
