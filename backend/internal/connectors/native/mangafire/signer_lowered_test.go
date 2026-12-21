package mangafire

import (
	"flag"
	"os"
	"strings"
	"testing"
)

// updateLoweredSigner rewrites signer_bundle.lowered.js instead of checking
// it:
//
//	go test ./internal/connectors/native/mangafire/ -run TestLoweredSignerBundleIsCurrent -update-signer
var updateLoweredSigner = flag.Bool("update-signer", false, "rewrite signer_bundle.lowered.js from signer_bundle.js")

const (
	signerBundleSourceFile  = "signer_bundle.js"
	signerBundleLoweredFile = "signer_bundle.lowered.js"
)

// TestLoweredSignerBundleIsCurrent pins the embedded, lowered signer to the
// upstream bundle beside it: lowering signer_bundle.js again must give the
// bytes the server embeds. That is what keeps the two from drifting — a
// refreshed signer_bundle.js whose lowered copy was not regenerated would
// leave the server starting with the old keys — and it is where an esbuild
// upgrade that lowers differently shows up, to be regenerated on purpose.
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
