package configlayout

import "github.com/lycaon/lycaon/internal/hostos"

// Install is how a platform's release package places the host and its
// payloads. It is declared here for every platform; a platform without a
// declaration has no installed layout and ships no local generation.
type Install struct {
	// AppBundle is true where the host runs as the helper inside the outer
	// application bundle, whose Contents holds the payloads.
	AppBundle bool
	// PackageRoot is the native package's install root, with the host in its
	// bin directory.
	PackageRoot string
	// Generation is the packaged local generation runtime.
	Generation Generation
}

// Generation is the local generation runtime a release package ships.
type Generation struct {
	// Backend names the compute backend and its seed model directory under
	// generation/models; "" means the platform ships no local generation.
	Backend string
	// MetalLibrary is the compiled shader library under generation that the
	// backend loads, if it needs one.
	MetalLibrary string
}

var installs = map[hostos.CatalogPlatform]Install{
	hostos.CatalogMacOS: {AppBundle: true, Generation: Generation{Backend: "mlx", MetalLibrary: "mlx.metallib"}},
	hostos.CatalogLinux: {PackageRoot: LinuxInstallRoot, Generation: Generation{Backend: "vulkan"}},
}

// HostInstall reports the running platform's declared layout.
func HostInstall() Install { return installs[hostos.Host{}.CatalogPlatform()] }
