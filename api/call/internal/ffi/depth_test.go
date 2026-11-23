package ffi_test

import (
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/iqhive/runtime.link/api/call/internal/ffi"
)

func TestParserNestingIsBounded(t *testing.T) {
	const helper = "RUNTIME_LINK_FFI_DEEP_TAG"
	if os.Getenv(helper) == "1" {
		debug.SetMaxStack(1 << 20)
		const depth = 2000
		tag := "f " + strings.Repeat("func(", depth) + "int" + strings.Repeat(")", depth)
		if _, _, err := ffi.ParseTag(tag); err == nil {
			panic("an excessively nested tag was accepted")
		}
		return
	}
	command := exec.Command(os.Args[0], "-test.run=^TestParserNestingIsBounded$")
	command.Env = append(os.Environ(), helper+"=1")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("nested parsing failed in the helper process: %v\n%s", err, output)
	}
}
