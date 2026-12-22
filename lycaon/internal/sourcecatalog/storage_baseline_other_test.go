//go:build !unix

package sourcecatalog

type processUsage struct {
	CPUSec     float64
	InBlocks   int64
	OutBlocks  int64
	ReadBytes  int64
	WriteBytes int64
}

func sampleProcessUsage() processUsage {
	return processUsage{}
}
