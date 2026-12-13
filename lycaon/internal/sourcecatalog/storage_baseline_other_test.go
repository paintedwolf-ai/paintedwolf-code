//go:build !unix

package sourcecatalog

func cpuTimeSeconds() float64 {
	return 0
}
