//go:build (windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

func withCATransaction(fn func()) bool {
	fn()
	return false
}
