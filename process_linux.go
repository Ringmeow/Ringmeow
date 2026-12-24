package main

import "syscall"

func restrictNewFiles() {
	syscall.Umask(0077)
}

func restartProcess(executable string, args, environment []string) error {
	return syscall.Exec(executable, args, environment) // #nosec G204 G702 -- restarts Ringmeow itself, with its own path and arguments
}
