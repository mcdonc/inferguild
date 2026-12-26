//go:build !linux && !darwin

package main

func fileOwner(path string) (int, int) {
	return -1, -1
}
