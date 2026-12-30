//go:build !grammar_subset || (grammar_subset_agda && grammar_subset_bitbake && grammar_subset_beancount)

package grammars

import "testing"

func TestLayoutScannersPreserveWideDepthsAndRejectPartialSnapshots(t *testing.T) {
	t.Run("agda", func(t *testing.T) {
		var scanner AgdaExternalScanner
		orig := scanner.Create().(*agdaState)
		orig.indents = append(orig.indents, 256, 300)

		buf := make([]byte, 64)
		n := scanner.Serialize(orig, buf)
		if n != 4 {
			t.Fatalf("Agda Serialize len = %d, want 4", n)
		}

		restored := scanner.Create().(*agdaState)
		scanner.Deserialize(restored, buf[:n])
		if len(restored.indents) != 3 || restored.indents[1] != 256 || restored.indents[2] != 300 {
			t.Fatalf("Agda restored indents = %v, want [0 256 300]", restored.indents)
		}

		// Partial snapshot (odd length) must be rejected cleanly.
		partial := scanner.Create().(*agdaState)
		scanner.Deserialize(partial, buf[:n-1])
		if len(partial.indents) != 1 || partial.indents[0] != 0 {
			t.Fatalf("Agda partial Deserialize indents = %v, want [0]", partial.indents)
		}
	})

	t.Run("bitbake", func(t *testing.T) {
		var scanner BitbakeExternalScanner
		orig := scanner.Create().(*pythonScannerState)
		orig.indents = append(orig.indents, 256, 512)

		buf := make([]byte, 64)
		n := scanner.Serialize(orig, buf)
		restored := scanner.Create().(*pythonScannerState)
		scanner.Deserialize(restored, buf[:n])
		if len(restored.indents) != 3 || restored.indents[1] != 256 || restored.indents[2] != 512 {
			t.Fatalf("Bitbake restored indents = %v, want [0 256 512]", restored.indents)
		}

		partial := scanner.Create().(*pythonScannerState)
		scanner.Deserialize(partial, buf[:n-1])
		if len(partial.indents) != 1 || partial.indents[0] != 0 {
			t.Fatalf("Bitbake partial Deserialize indents = %v, want [0]", partial.indents)
		}
	})

	t.Run("beancount", func(t *testing.T) {
		var scanner BeancountExternalScanner
		orig := scanner.Create().(*beancountState)
		orig.orgSectionStack = append(orig.orgSectionStack, 256, 300)

		buf := make([]byte, 64)
		n := scanner.Serialize(orig, buf)
		restored := scanner.Create().(*beancountState)
		scanner.Deserialize(restored, buf[:n])
		if len(restored.orgSectionStack) != 3 || restored.orgSectionStack[1] != 256 || restored.orgSectionStack[2] != 300 {
			t.Fatalf("Beancount restored stack = %v, want [0 256 300]", restored.orgSectionStack)
		}

		partial := scanner.Create().(*beancountState)
		scanner.Deserialize(partial, buf[:n-1])
		if len(partial.orgSectionStack) != 1 || partial.orgSectionStack[0] != 0 {
			t.Fatalf("Beancount partial Deserialize stack = %v, want [0]", partial.orgSectionStack)
		}
	})
}
