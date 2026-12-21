package mangafire

import (
	"bytes"
	"compress/flate"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"

	"github.com/gabriel/cross-site-tracker/backend/internal/connectors"
)

// MangaFire's API moved to /api/v2 on 2026-12-17, and with it the request
// token. Every request still carries a `vrf` query parameter, but it is now an
// HMAC, and every successful answer comes back sealed:
//
//	vrf      = keyID "." step "." base64url(HMAC-SHA256(signKey, step "\n" requestURI)[:12])
//	step     = floor(unix seconds / 600), in base 36
//	response = nonce(12) || AES-256-GCM(openKey, raw-deflate(JSON))
//
// requestURI is the path and query exactly as sent, without the vrf itself.
// The server accepts the current step and its two neighbours and answers a
// bad token with 403 and a JSON code: missing_token, invalid_token,
// token_expired, or key_retired once MangaFire has shipped new keys.
//
// The key ID and both keys are what every visitor's browser gets, compiled
// into MangaFire's obfuscated bundle (its "polyfill" chunk) behind a VM only
// that bundle runs. The page also carries a sealed window.__config, but it
// plays no part in the keys: any config, or none, reads the same ones. So the
// connector reads them the way it read the old token: it runs that bundle
// (signer_bundle.js, lowered into signer_bundle.lowered.js) in goja and keeps
// what the bundle hands crypto.subtle.importKey. Signing and opening are then
// done here, in Go — the bundle is only asked for the keys.
//
// MangaFire ships new keys about every two days. The embedded bundle is only
// where a process starts: when the API retires its keys, the connector reads
// the chunk the live site serves now, lowers it and runs it the same way
// (liveKeys in keys.go), and carries on with those.
//
// Measured against the live site on 2026-12-17, see signer_bundle.README.md.

// signerBundleLowered is MangaFire's own obfuscated "polyfill" chunk
// (signer_bundle.js, kept beside it byte for byte) after the test that checks
// it lowered it to what goja parses (TestLoweredSignerBundleIsCurrent). Never
// edit it by hand.
//
//go:embed signer_bundle.lowered.js
var signerBundleLowered string

const (
	// tokenStepSeconds is the bundle's _TIME_STEP_SECONDS.
	tokenStepSeconds = 600
	// tokenMACBytes is how much of the HMAC the token keeps: 16 base64url
	// characters.
	tokenMACBytes = 12
	// apiKeyBytes is the bundle's _KEY_LENGTH, for both keys.
	apiKeyBytes = 32
)

// readKeysTimeout bounds one run of the bundle, which is otherwise trusted to
// finish: it is someone else's code, and a change in it must not hang a poll.
// A run takes about 1.5 s on a desktop and a few on the Pi, once per process.
// A variable only so race builds of the tests can raise it (signer_race_test.go).
var readKeysTimeout = time.Minute

// signerHostShim is the browser the bundle believes it runs in: just the
// globals it touches while loading and while reading its keys. It does no
// real work in the page — the token and the response format are handled in
// Go — so stubs suffice, except for three things that must be real:
//
//   - atob, which decodes the key material;
//   - Uint8Array.from over a string, which browsers allow and goja does not
//     (it throws "Value is not an object", which the bundle swallows and
//     reads as "no keys");
//   - crypto.subtle.importKey, which records the raw key bytes the bundle
//     imports. That record is the whole point of running it.
const signerHostShim = `
var globalThis = this;
var window = this;
var self = this;
var navigator = { appCodeName: "Mozilla", userAgent: "__BROWSER_USER_AGENT__", appName: "Netscape", platform: "Win32", language: "en-US", languages: ["en-US", "en"] };
var location = { hostname: "mangafire.to", host: "mangafire.to", origin: "https://mangafire.to", protocol: "https:", href: "https://mangafire.to/", pathname: "/", search: "", hash: "", port: "" };
var __ls = {};
var localStorage = {
  getItem: function(k){ return Object.prototype.hasOwnProperty.call(__ls, k) ? __ls[k] : null; },
  setItem: function(k, v){ __ls[k] = String(v); },
  removeItem: function(k){ delete __ls[k]; },
  clear: function(){ __ls = {}; }
};
var sessionStorage = localStorage;
var document = {
  cookie: "",
  referrer: "",
  readyState: "complete",
  location: location,
  documentElement: {},
  head: { appendChild: function(){} },
  body: { appendChild: function(){} },
  querySelector: function(){ return null; },
  querySelectorAll: function(){ return []; },
  getElementById: function(){ return null; },
  getElementsByTagName: function(){ return []; },
  getElementsByClassName: function(){ return []; },
  createElement: function(){ return { style: {}, setAttribute: function(){}, appendChild: function(){} }; },
  addEventListener: function(){},
  removeEventListener: function(){}
};
var console = { log: function(){}, warn: function(){}, error: function(){}, info: function(){}, debug: function(){} };
function setTimeout(f){ if (typeof f === "function") { f(); } return 0; }
function setInterval(){ return 0; }
function clearTimeout(){}
function clearInterval(){}
function queueMicrotask(f){ if (typeof f === "function") { f(); } }
function addEventListener(){}
function removeEventListener(){}
var performance = { now: function(){ return 0; } };
function URLSearchParams(){}
function FormData(){}
function Blob(){}
var XMLHttpRequest, fetch, Request, Response, Headers, ReadableStream;
(function(){
  var from = Uint8Array.from;
  Uint8Array.from = function(source, map, thisArg){
    if (typeof source === "string") { source = source.split(""); }
    return from.call(this, source, map, thisArg);
  };
})();
var __b64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
function btoa(s){
  var out = "", i = 0;
  while (i < s.length){
    var c1 = s.charCodeAt(i++), c2 = s.charCodeAt(i++), c3 = s.charCodeAt(i++);
    var e1 = c1 >> 2, e2 = ((c1 & 3) << 4) | (c2 >> 4), e3 = ((c2 & 15) << 2) | (c3 >> 6), e4 = c3 & 63;
    if (isNaN(c2)) { e3 = e4 = 64; } else if (isNaN(c3)) { e4 = 64; }
    out += __b64.charAt(e1) + __b64.charAt(e2) + (e3 === 64 ? "=" : __b64.charAt(e3)) + (e4 === 64 ? "=" : __b64.charAt(e4));
  }
  return out;
}
function atob(s){
  s = String(s).replace(/=+$/, ""); var out = "", bits = 0, val = 0;
  for (var i = 0; i < s.length; i++){
    var idx = __b64.indexOf(s.charAt(i)); if (idx < 0) { continue; }
    val = (val << 6) | idx; bits += 6;
    if (bits >= 8){ bits -= 8; out += String.fromCharCode((val >> bits) & 0xFF); }
  }
  return out;
}
function TextEncoder(){}
TextEncoder.prototype.encode = function(str){
  str = String(str === undefined ? "" : str);
  var bytes = [];
  for (var i = 0; i < str.length; i++){
    var c = str.charCodeAt(i);
    if (c < 0x80) { bytes.push(c); }
    else if (c < 0x800) { bytes.push(0xC0 | (c >> 6), 0x80 | (c & 0x3F)); }
    else if (c >= 0xD800 && c <= 0xDBFF) {
      var c2 = str.charCodeAt(++i);
      var cp = 0x10000 + ((c & 0x3FF) << 10) + (c2 & 0x3FF);
      bytes.push(0xF0 | (cp >> 18), 0x80 | ((cp >> 12) & 0x3F), 0x80 | ((cp >> 6) & 0x3F), 0x80 | (cp & 0x3F));
    } else { bytes.push(0xE0 | (c >> 12), 0x80 | ((c >> 6) & 0x3F), 0x80 | (c & 0x3F)); }
  }
  return new Uint8Array(bytes);
};
function TextDecoder(){}
TextDecoder.prototype.decode = function(buf){
  var arr = buf instanceof Uint8Array ? buf : new Uint8Array(buf);
  var out = "", i = 0;
  while (i < arr.length){
    var c = arr[i++];
    if (c < 0x80) { out += String.fromCharCode(c); }
    else if (c < 0xE0) { out += String.fromCharCode(((c & 0x1F) << 6) | (arr[i++] & 0x3F)); }
    else if (c < 0xF0) { out += String.fromCharCode(((c & 0x0F) << 12) | ((arr[i++] & 0x3F) << 6) | (arr[i++] & 0x3F)); }
    else { var cp = ((c & 0x07) << 18) | ((arr[i++] & 0x3F) << 12) | ((arr[i++] & 0x3F) << 6) | (arr[i++] & 0x3F); cp -= 0x10000; out += String.fromCharCode(0xD800 + (cp >> 10), 0xDC00 + (cp & 0x3FF)); }
  }
  return out;
};
var __importedKeys = [];
function SubtleCrypto(){}
SubtleCrypto.prototype.importKey = function(format, data, algorithm, extractable, usages){
  var view = data instanceof Uint8Array ? data : new Uint8Array(data.buffer ? data.buffer : data);
  var hexBytes = "";
  for (var i = 0; i < view.length; i++) { hexBytes += (view[i] < 16 ? "0" : "") + view[i].toString(16); }
  var name = typeof algorithm === "string" ? algorithm : (algorithm && algorithm.name);
  __importedKeys.push({ format: String(format), name: String(name), hex: hexBytes });
  return Promise.resolve({ type: "secret", extractable: false, algorithm: { name: name }, usages: usages });
};
var crypto = {
  subtle: new SubtleCrypto(),
  getRandomValues: function(a){ for (var i = 0; i < a.length; i++) { a[i] = 0; } return a; }
};
`

// readKeysScript finds the bundle's namespace object by the function it
// carries rather than by its name (vmO_cf0994 in the 2026-12-17 build, which
// a rebuild renames), asks it for the keys, and returns the key ID: the one
// string the answer carries, next to the two imported keys.
const readKeysScript = `
(function () {
  var names = Object.getOwnPropertyNames(globalThis);
  for (var i = 0; i < names.length; i++) {
    var value;
    try { value = globalThis[names[i]]; } catch (e) { continue; }
    if (!value || typeof value !== "object" || typeof value._readKeys !== "function") { continue; }
    __importedKeys = [];
    var keys = value._readKeys();
    if (!keys || typeof keys !== "object") { return ""; }
    for (var name in keys) {
      if (typeof keys[name] === "string" && keys[name] !== "") { return keys[name]; }
    }
    return "";
  }
  throw new Error("the bundle defines no _readKeys");
})()
`

var (
	signerProgramOnce sync.Once
	signerProgram     *goja.Program
	signerProgramErr  error
)

// compiledSigner parses the ~400 KB bundle once per process; each key read
// then only runs it.
func compiledSigner() (*goja.Program, error) {
	signerProgramOnce.Do(func() {
		signerProgram, signerProgramErr = goja.Compile("signer_bundle.lowered.js", signerBundleLowered, false)
		if signerProgramErr != nil {
			signerProgramErr = fmt.Errorf("parse mangafire signer bundle: %w", signerProgramErr)
		}
	})
	return signerProgram, signerProgramErr
}

// apiKeys are the page's API keys: the ID the token names, the key that signs
// requests and the cipher that opens responses.
type apiKeys struct {
	id     string
	sign   []byte
	sealed cipher.AEAD
}

func newAPIKeys(id string, signKey, openKey []byte) (*apiKeys, error) {
	id = strings.TrimSpace(id)
	if id == "" || strings.ContainsAny(id, ".&?=# ") {
		return nil, fmt.Errorf("mangafire key id %q is unusable", id)
	}
	if len(signKey) != apiKeyBytes || len(openKey) != apiKeyBytes {
		return nil, fmt.Errorf("mangafire keys are %d and %d bytes, want %d each", len(signKey), len(openKey), apiKeyBytes)
	}
	block, err := aes.NewCipher(openKey)
	if err != nil {
		return nil, fmt.Errorf("mangafire response key: %w", err)
	}
	sealed, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("mangafire response key: %w", err)
	}
	return &apiKeys{id: id, sign: append([]byte(nil), signKey...), sealed: sealed}, nil
}

// readAPIKeys runs the vendored bundle and returns the keys it imports.
func readAPIKeys() (*apiKeys, error) {
	program, err := compiledSigner()
	if err != nil {
		return nil, err
	}
	return runSigner(program)
}

// readAPIKeysFromLowered runs a bundle lowered from the chunk the live site
// serves (see liveKeys). It is parsed afresh: it is read once per key rotation.
func readAPIKeysFromLowered(name string, lowered string) (*apiKeys, error) {
	program, err := goja.Compile(name, lowered, false)
	if err != nil {
		return nil, fmt.Errorf("parse mangafire signer bundle %s: %w", name, err)
	}
	return runSigner(program)
}

// runSigner runs a lowered bundle in a fresh runtime and returns the keys it
// hands crypto.subtle.importKey.
func runSigner(program *goja.Program) (*apiKeys, error) {
	rt := goja.New()
	timer := time.AfterFunc(readKeysTimeout, func() { rt.Interrupt("mangafire signer bundle timed out") })
	defer timer.Stop()

	shim := strings.ReplaceAll(signerHostShim, "__BROWSER_USER_AGENT__", connectors.BrowserUserAgent)
	if _, err := rt.RunString(shim); err != nil {
		return nil, fmt.Errorf("init mangafire signer host shim: %w", err)
	}
	if _, err := rt.RunProgram(program); err != nil {
		return nil, fmt.Errorf("load mangafire signer bundle: %w", err)
	}
	idValue, err := rt.RunString(readKeysScript)
	if err != nil {
		return nil, fmt.Errorf("mangafire signer bundle: %w", err)
	}

	// Through JSON rather than rt.ExportTo, which maps fields by their Go
	// names and ignores json tags: it left both keys empty.
	importedJSON, err := rt.RunString(`JSON.stringify(__importedKeys)`)
	if err != nil {
		return nil, fmt.Errorf("read the keys the mangafire bundle imported: %w", err)
	}
	var signKey, openKey []byte
	var imported []struct {
		Name string `json:"name"`
		Hex  string `json:"hex"`
	}
	if err := json.Unmarshal([]byte(importedJSON.String()), &imported); err != nil {
		return nil, fmt.Errorf("read the keys the mangafire bundle imported: %w", err)
	}
	for _, key := range imported {
		raw, err := hex.DecodeString(key.Hex)
		if err != nil {
			return nil, fmt.Errorf("mangafire bundle imported a malformed %s key: %w", key.Name, err)
		}
		switch strings.ToUpper(key.Name) {
		case "HMAC":
			signKey = raw
		case "AES-GCM":
			openKey = raw
		}
	}
	id := ""
	if idValue != nil && !goja.IsUndefined(idValue) && !goja.IsNull(idValue) {
		id = idValue.String()
	}
	if id == "" && signKey == nil && openKey == nil {
		return nil, errors.New("the mangafire bundle imported no keys")
	}
	return newAPIKeys(id, signKey, openKey)
}

// token is the vrf for a request to requestURI (path and query, as sent,
// without the vrf) at the given time.
func (keys *apiKeys) token(requestURI string, now time.Time) string {
	step := strconv.FormatInt(now.Unix()/tokenStepSeconds, 36)
	mac := hmac.New(sha256.New, keys.sign)
	_, _ = io.WriteString(mac, step+"\n"+requestURI)
	return keys.id + "." + step + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:tokenMACBytes])
}

// errSealedBody marks a response the keys could not open: MangaFire sealed it
// with newer keys than the connector's.
var errSealedBody = errors.New("mangafire response does not open with the current keys")

// open turns a sealed response body into its JSON: the nonce, the AES-GCM
// ciphertext and tag, and inside it raw deflate. The inflated size is capped
// like every other fetch, so a hostile body cannot expand without bound.
func (keys *apiKeys) open(body []byte) ([]byte, error) {
	nonceSize := keys.sealed.NonceSize()
	if len(body) < nonceSize+keys.sealed.Overhead() {
		return nil, fmt.Errorf("%w: %d bytes is shorter than a sealed answer", errSealedBody, len(body))
	}
	compressed, err := keys.sealed.Open(nil, body[:nonceSize], body[nonceSize:], nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errSealedBody, err)
	}
	plain, err := io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(compressed)), connectors.DefaultMaxFetchBytes+1))
	if err != nil {
		return nil, fmt.Errorf("inflate mangafire response: %w", err)
	}
	if int64(len(plain)) > connectors.DefaultMaxFetchBytes {
		return nil, fmt.Errorf("mangafire response inflates past %d bytes", connectors.DefaultMaxFetchBytes)
	}
	return plain, nil
}
