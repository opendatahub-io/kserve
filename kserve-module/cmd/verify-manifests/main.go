package main

import (
	"fmt"
	"os"

	"github.com/opendatahub-io/kserve-module/pkg/kservemodule"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintf(os.Stderr, "usage: %s <manifest-root>\n", os.Args[0])
		os.Exit(2)
	}
	if err := kservemodule.VerifyImageParams(os.Args[1]); err != nil {
		fmt.Fprintf(os.Stderr, "manifest image parameter verification failed:\n%v\n", err)
		os.Exit(1)
	}
}
