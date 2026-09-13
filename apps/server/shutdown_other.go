//go:build !windows && !lite

package main

func platformShutdown() <-chan struct{} { return nil }
