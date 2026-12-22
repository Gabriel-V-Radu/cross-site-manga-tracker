package mangafire

import (
	"bytes"
	"strings"
	"testing"
)

// fakeChunk is a polyfill chunk reduced to what lowering and key reading touch:
// the runtime import, the namespace object declared by namespace, _readKeys on
// it importing both keys, and the export statement.
func fakeChunk(namespace string) string {
	return `import{n as e}from"./rolldown-runtime-test0001.js";const t=globalThis,` + namespace + `;var x={};e(x,{});` +
		`function Nr(){return{ko:"abc",` +
		`ja:crypto.subtle.importKey("raw",new Uint8Array(32).fill(17),{name:"HMAC",hash:"SHA-256"},!1,["sign"]),` +
		`es:crypto.subtle.importKey("raw",new Uint8Array(32).fill(34),{name:"AES-GCM"},!1,["decrypt"])}}` +
		`n._base64Url=1,n._readKeys=Nr,n.init=2;export{x as t};`
}

// MangaFire's obfuscator has put the object carrying _readKeys on the global
// (builds up to 2026-12-21) and in a constant of the module (2026-12-22, which
// the first run-time renewal could not see into). The keys are read from both.
func TestLoweredChunkGivesUpItsKeysWhereverTheNamespaceIs(t *testing.T) {
	for name, namespace := range map[string]string{
		"a global":                 `n=t.vmk_28cfbf||(t.vmk_28cfbf={"__proto__":null})`,
		"a constant of the module": `n={"__proto__":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			lowered, err := lowerSignerBundle(fakeChunk(namespace))
			if err != nil {
				t.Fatal(err)
			}
			keys, err := readAPIKeysFromLowered("chunk.js", lowered)
			if err != nil {
				t.Fatalf("read keys: %v", err)
			}
			if keys.id != "abc" || !bytes.Equal(keys.sign, bytes.Repeat([]byte{17}, apiKeyBytes)) {
				t.Fatalf("keys = %q, %x", keys.id, keys.sign)
			}
		})
	}
}

// A chunk that no longer assigns _readKeys once is a new shape: lowering says
// so by name instead of leaving goja to find nothing.
func TestLoweringNamesAChunkWithoutReadKeys(t *testing.T) {
	chunk := strings.Replace(fakeChunk(`n={"__proto__":null}`), "n._readKeys=Nr", "n._keys=Nr", 1)
	if _, err := lowerSignerBundle(chunk); err == nil || !strings.Contains(err.Error(), "_readKeys") {
		t.Fatalf("err = %v, want one naming _readKeys", err)
	}
}
