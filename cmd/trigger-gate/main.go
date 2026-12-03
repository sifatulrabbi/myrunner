package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/sifatulrabbi/myrunner/internal/triggergate"
)

func main() {
	privateReposOnly := flag.Bool("private-repos-only", false, "also refuse every Job from a public repository")
	flag.Parse()
	eventName := os.Getenv("GITHUB_EVENT_NAME")
	payload, err := os.ReadFile(os.Getenv("GITHUB_EVENT_PATH"))
	if err != nil {
		refuse(fmt.Errorf("refused %s: the event payload is unreadable: %w", eventName, err))
	}
	if err := triggergate.Check(eventName, payload, triggergate.Policy{PrivateReposOnly: *privateReposOnly}); err != nil {
		refuse(err)
	}
	fmt.Printf("Trusted trigger gate: %s allowed\n", eventName)
}

func refuse(err error) {
	fmt.Printf("::error title=Trusted trigger gate::%s\n", workflowCommandEscaper.Replace(err.Error()))
	os.Exit(1)
}

var workflowCommandEscaper = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
