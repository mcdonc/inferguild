//go:build !unix

package main

func limitCoreDumps() error { return nil }
