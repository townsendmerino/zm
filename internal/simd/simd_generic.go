//go:build !(go1.27 && goexperiment.simd && (arm64 || amd64))

package simd

func SIMDEnabled() bool { return false }

func ClassifyBlock64(p *[64]byte) LineBlockMasks {
	return classifySWAR64(p)
}
