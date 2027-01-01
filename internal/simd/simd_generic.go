//go:build !(go1.27 && goexperiment.simd && (arm64 || amd64))

package simd

func SIMDEnabled() bool { return false }

func NewlineMask64(p *[64]byte) uint64 {
	return newlineMaskSWAR64(p)
}

func ClassifyBlock64(p *[64]byte) LineBlockMasks {
	return classifySWAR64(p)
}

func CommonPrefixBytes(a, b []byte) int {
	return commonPrefixSWAR(a, b)
}

func CommonSuffixBytes(a, b []byte) int {
	return commonSuffixSWAR(a, b)
}

func HasMultilineLexemes(b []byte) bool {
	return hasMultilineLexemesGeneric(b)
}
