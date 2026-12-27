package main

import (
	"fmt"
	"log"
	"os"

	"github.com/randy-girard/flynn/pkg/cliutil"
)

func promptYesNo(msg string) (bool, error) {
	yes, err := cliutil.Confirm(os.Stdin, os.Stdout, msg)
	if err != nil {
		err = fmt.Errorf("%w. Nothing was changed", err)
	}
	return yes, err
}

func promptReplaceRemote(remote string) (bool, error) {
	remotes, err := gitRemoteNames()
	if err != nil {
		return false, err
	}
	for _, r := range remotes {
		if r == remote {
			fmt.Println("There is already a git remote called", remote)
			yes, err := promptYesNo("Are you sure you want to replace it?")
			if err != nil {
				return false, fmt.Errorf("%w; use --yes, or another name for the remote", err)
			}
			if !yes {
				log.Println("The remote was not created. Please declare the desired local git remote name with --remote flag.")
				return false, nil
			}
		}
	}
	return true, nil
}
