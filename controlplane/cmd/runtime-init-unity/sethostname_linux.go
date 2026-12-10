package main

import "syscall"

// sethostname sets the kernel's hostname in the container's UTS namespace.
func sethostname(name string) error {
	return syscall.Sethostname([]byte(name))
}
