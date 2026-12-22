//go:build !unix

package core

func openNonBlockFlag() int {
	return 0
}
