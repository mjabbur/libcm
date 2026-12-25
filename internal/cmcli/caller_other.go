//go:build !linux

package cmcli

func detectCallerFromAncestors() string { return "" }
