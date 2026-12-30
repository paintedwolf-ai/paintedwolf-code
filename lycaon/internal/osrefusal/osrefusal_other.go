//go:build !darwin && !linux

package osrefusal

func classifyEPERM(string) Kind {
	return KindSystemRefused
}

func checkCreateInDir(string) (Refusal, bool) {
	return Refusal{}, false
}
