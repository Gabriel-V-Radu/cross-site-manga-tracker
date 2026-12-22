package mangafire

import (
	"fmt"
	"regexp"
	"strings"

	esbuild "github.com/evanw/esbuild/pkg/api"
)

// loweredSignerHeader opens every lowered bundle, the embedded one and the ones
// read from the live site alike.
const loweredSignerHeader = "// Code generated from signer_bundle.js by TestLoweredSignerBundleIsCurrent -update-signer; DO NOT EDIT.\n"

// signerRuntimeImport is the bundle's one import: the bundler's runtime chunk,
// for its module-namespace helper. Lowering inlines that helper instead of
// bundling the runtime chunk, because the bundle assigns to the imported
// binding, which esbuild refuses to bundle ("Cannot assign to ... because it is
// a constant"). A build that imports anything else fails here, by name.
var signerRuntimeImport = regexp.MustCompile(`import\{n as ([A-Za-z_$][\w$]*)\}from"\./rolldown-runtime-[\w-]+\.js";`)

// signerExports is the bundle's export statement. Nothing reads the exports —
// the keys are reached through the bundle's namespace object (see
// signerNamespace and readKeysScript) — so it is dropped.
var signerExports = regexp.MustCompile(`export\{[^}]*\};?\s*$`)

// signerNamespace is where the bundle hangs _readKeys on its namespace object.
// Up to the 2026-12-21 build that object was a global (t.vmk_28cfbf||(…)) and
// readKeysScript found it there; since the 2026-12-22 one it is a constant of
// the module, which nothing outside can see. Lowering publishes it at this
// assignment, under signerNamespaceGlobal, so either shape is found.
var signerNamespace = regexp.MustCompile(`([A-Za-z_$][\w$]*)\._readKeys=`)

const signerNamespaceGlobal = "__signerNamespace"

// signerRuntimeHelper is rolldown's __export (the runtime chunk's `s`,
// exported as `n`), written out: it builds a frozen namespace object from a
// map of getters.
const signerRuntimeHelper = `(e,n)=>{let r=Object.setPrototypeOf({},null);for(var i in e)Object.defineProperty(r,i,{get:e[i],enumerable:!0});return n&1||Object.defineProperty(r,Symbol.toStringTag,{value:"Module"}),n&2?r:Object.preventExtensions(r)}`

// lowerSignerBundle turns the upstream chunk into a script goja runs: its one
// import becomes the inlined runtime helper, its export statement goes, the
// object carrying _readKeys is published (signerNamespace), and esbuild lowers
// the modern syntax (async generators in the axios it carries) to ES2017.
//
// It runs in two places. The tests lower the vendored signer_bundle.js into the
// embedded signer_bundle.lowered.js, and the server lowers the chunk the live
// site serves when MangaFire has retired the embedded keys (see liveKeys).
// The second is why esbuild is linked into the server again: it costs 4.7 MB
// of the linux/arm64 binary, and was taken out in 2026-11 while the keys lived
// for weeks; since the 2026-12-17 relaunch they have lasted about two days.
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
	if found := len(signerNamespace.FindAllStringIndex(source, -1)); found != 1 {
		return "", fmt.Errorf("transpile mangafire signer: expected exactly one assignment of _readKeys, found %d", found)
	}
	source = signerNamespace.ReplaceAllString(source, "(globalThis."+signerNamespaceGlobal+"=${1})._readKeys=")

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
