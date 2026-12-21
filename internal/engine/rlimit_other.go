//go:build !unix

package engine

// RaiseFDLimit is a no-op on non-Unix platforms.
func RaiseFDLimit(target uint64) (uint64, error) {
	return target, nil
}
