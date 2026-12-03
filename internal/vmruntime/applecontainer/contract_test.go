//go:build contract

package applecontainer_test

import (
	"os"
	"testing"

	"github.com/sifatulrabbi/myrunner/internal/vmruntime/applecontainer"
	"github.com/sifatulrabbi/myrunner/internal/vmruntime/vmruntimetest"
)

func TestAppleContainerMeetsTheVMRuntimeContract(t *testing.T) {
	image := os.Getenv("MYRUNNER_BASE_IMAGE")
	if image == "" {
		image = "myrunner-base:dev"
	}
	stateDir, err := os.MkdirTemp("/tmp", "myrunner-contract-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(stateDir) })

	vmruntimetest.RunContract(t, applecontainer.New(applecontainer.Config{
		Image:    image,
		StateDir: stateDir,
	}))
}
