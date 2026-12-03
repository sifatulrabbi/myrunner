package main

import (
	"os"
	"os/exec"
)

func main() {
	hook := exec.Command(os.Args[2], os.Args[3:]...)
	hook.Stdout, hook.Stderr = os.Stdout, os.Stderr
	hook.Run()
	os.WriteFile(os.Args[1], []byte("the next step ran\n"), 0o600)
}
