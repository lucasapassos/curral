//go:build !linux

package server

import "errors"

func workerFence(path, worker, revision string) (string, string, error) {
	return "", "", errors.New("worker fencing requires Linux")
}
