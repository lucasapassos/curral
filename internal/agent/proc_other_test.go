//go:build agent && !unix

package agent

func processAlive(pid int) bool { return false }
