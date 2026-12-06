package browserengine

// PinnedChromeHeadlessShell selects the managed browser version on every platform.
const PinnedChromeHeadlessShell = "158.0.8127.107"

// pinnedChromeHeadlessShellSHA256 maps artifact IDs to reviewed archive hashes.
var pinnedChromeHeadlessShellSHA256 = map[string]string{
	"mac-arm64":   "9ab7c86e4bee7ad5d0d6ae4eb7f23ebf82392cb404ed1e92664095bd152265e7",
	"mac-x64":     "342b6f94805bc36cfd19118e34991d8416956d79189cf027c6c1fd74d75b91b7",
	"linux64":     "a471489f6d63a8bf235009d2a74f4465e9adff3c79eb8620602775a284b999af",
	"linux-arm64": "efa5fb5763113b9ef27ca815ec53550e20626c033681a59a7f00bbbde7a59bcd",
	"win64":       "8d16d67cab7cd6a45a90af8cb56446c02afad7e5d6f2e3741f026054607b7de8",
	"win32":       "ecca3c8c728ca1f3c46527f4e9f1663207d239fcf64117e4a3b0b70044742411",
}

// chromeForTestingBase is the CfT storage origin (overridable in tests).
var chromeForTestingBase = "https://storage.googleapis.com/chrome-for-testing-public"
