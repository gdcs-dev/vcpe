//go:build !linux

package main

import "errors"

// sethostname: the unity image is Linux; elsewhere (the tests' host) there is
// no container hostname to set.
func sethostname(string) error {
	return errors.New("setting the hostname needs Linux")
}
