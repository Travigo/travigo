package main

import (
	"fmt"
	"os"

	"github.com/travigo/travigo/pkg/developerapi"
)

func main() {
	if err := developerapi.ValidateContract(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("Developer API OpenAPI contract matches runtime policy")
}
