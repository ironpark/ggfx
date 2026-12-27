//go:build (windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

func caTransactionBegin() bool {
	return false
}

func caTransactionEnd(bool) {}

func withCATransaction(fn func()) bool {
	fn()
	return false
}
