//go:build !darwin

package zigdriver

func withCATransaction(fn func()) bool {
	fn()
	return false
}
