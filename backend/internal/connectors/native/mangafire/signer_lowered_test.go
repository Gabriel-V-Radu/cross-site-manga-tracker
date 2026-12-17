package mangafire

import (
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	esbuild "github.com/evanw/esbuild/pkg/api"
)

// updateLoweredSigner rewrites signer_bundle.lowered.js instead of checking
// it:
//
//	go test ./internal/connectors/native/mangafire/ -run TestLoweredSignerBundleIsCurrent -update-signer
var updateLoweredSigner = flag.Bool("update-signer", false, "rewrite signer_bundle.lowered.js from signer_bundle.js")

const (
	signerBundleSourceFile  = "signer_bundle.js"
	signerBundleLoweredFile = "signer_bundle.lowered.js"
	loweredSignerHeader     = "// Code generated from signer_bundle.js by TestLoweredSignerBundleIsCurrent -update-signer; DO NOT EDIT.\n"
)

// signerRuntimeImport is the bundle's one import: the bundler's runtime chunk,
// for its module-namespace helper. Lowering inlines that helper instead of
// bundling the runtime chunk, because the bundle assigns to the imported
// binding, which esbuild refuses to bundle ("Cannot assign to ... because it is
// a constant"). A build that imports anything else fails here, by name.
var signerRuntimeImport = regexp.MustCompile(`import\{n as ([A-Za-z_$][\w$]*)\}from"\./rolldown-runtime-[\w-]+\.js";`)

// signerExports is the bundle's export statement. Nothing reads the exports —
// the keys are reached through the namespace object the bundle puts on the
// global (see readKeysScript) — so it is dropped.
var signerExports = regexp.MustCompile(`export\{[^}]*\};?\s*$`)

// signerRuntimeHelper is rolldown's __export (the runtime chunk's `s`,
// exported as `n`), written out: it builds a frozen namespace object from a
// map of getters.
const signerRuntimeHelper = `(e,n)=>{let r=Object.setPrototypeOf({},null);for(var i in e)Object.defineProperty(r,i,{get:e[i],enumerable:!0});return n&1||Object.defineProperty(r,Symbol.toStringTag,{value:"Module"}),n&2?r:Object.preventExtensions(r)}`

// lowerSignerBundle turns the upstream chunk into a script goja runs: its one
// import becomes the inlined runtime helper, its export statement goes, and
// esbuild lowers the modern syntax (async generators in the axios it carries)
// to ES2017. It lives in the tests: the server embeds the result, so esbuild —
// 4.7 MB of the server's 38 on the Pi's linux/arm64 — is neither linked into
// it nor compiled for the image.
//
// The "use strict" matters. The chunk is an ES module, so strict; once its
// import and export are gone esbuild would read it as a sloppy script and
// lower its block-level functions with sloppy hoisting, which declares a var
// in the enclosing function — there, one that shadows the obfuscator's
// constant pool, and the bundle dies on load.
func lowerSignerBundle(source string) (string, error) {
	imports := signerRuntimeImport.FindAllStringSubmatch(source, -1)
	if len(imports) != 1 || strings.Count(source, "import{") != 1 {
		return "", fmt.Errorf("transpile mangafire signer: expected exactly one rolldown-runtime import, found %d matching of %d", len(imports), strings.Count(source, "import{"))
	}
	source = strings.Replace(source, imports[0][0], "var "+imports[0][1]+"="+signerRuntimeHelper+";", 1)
	if !signerExports.MatchString(source) {
		return "", fmt.Errorf("transpile mangafire signer: no trailing export statement")
	}
	source = signerExports.ReplaceAllString(source, "")

	result := esbuild.Transform(`"use strict";`+source, esbuild.TransformOptions{
		Loader: esbuild.LoaderJS,
		Format: esbuild.FormatIIFE,
		Target: esbuild.ES2017,
	})
	if len(result.Errors) > 0 {
		messages := make([]string, 0, len(result.Errors))
		for _, message := range result.Errors {
			messages = append(messages, message.Text)
		}
		return "", fmt.Errorf("transpile mangafire signer: %s", strings.Join(messages, "; "))
	}
	return loweredSignerHeader + string(result.Code), nil
}

// TestLoweredSignerBundleIsCurrent pins the embedded, lowered signer to the
// upstream bundle beside it: lowering signer_bundle.js again must give the
// bytes the server embeds. That is what keeps the two from drifting — a
// refreshed signer_bundle.js whose lowered copy was not regenerated would
// leave the server signing with the old one — and it is where an esbuild
// upgrade that lowers differently shows up, to be regenerated on purpose.
// TestSignerMatchesBrowserVectors then checks that what is embedded mints the
// tokens the browser does.
func TestLoweredSignerBundleIsCurrent(t *testing.T) {
	source, err := os.ReadFile(signerBundleSourceFile)
	if err != nil {
		t.Fatalf("read the upstream bundle: %v", err)
	}
	lowered, err := lowerSignerBundle(string(source))
	if err != nil {
		t.Fatal(err)
	}

	if *updateLoweredSigner {
		if err := os.WriteFile(signerBundleLoweredFile, []byte(lowered), 0o644); err != nil {
			t.Fatalf("write %s: %v", signerBundleLoweredFile, err)
		}
		t.Logf("wrote %s (%d bytes); run the tests again without -update-signer", signerBundleLoweredFile, len(lowered))
		return
	}

	if signerBundleLowered == lowered {
		return
	}
	hint := "regenerate it with: go test ./internal/connectors/native/mangafire/ -run TestLoweredSignerBundleIsCurrent -update-signer"
	if strings.ReplaceAll(signerBundleLowered, "\r\n", "\n") == lowered {
		hint = "it differs only in line endings: the file must be checked out as it is stored (see .gitattributes), not converted to CRLF"
	}
	t.Fatalf("%s (%d bytes) is not %s lowered (%d bytes); %s",
		signerBundleLoweredFile, len(signerBundleLowered), signerBundleSourceFile, len(lowered), hint)
}

// TestLoweredSignerNeedsNoTranspilerAtRuntime keeps esbuild out of the server:
// nothing but the tests may import it, or the binary carries it again.
func TestLoweredSignerNeedsNoTranspilerAtRuntime(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("list the package: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if strings.Contains(string(source), `"github.com/evanw/esbuild`) {
			t.Errorf("%s imports esbuild: the signer is lowered ahead of time so the server does not link it", name)
		}
	}
}
