package main

import (
	"fmt"
	"io"
)

// finishAcceptHook lets tests see (and interrupt) the accept of each repo.
var finishAcceptHook func(repo string)

// joinFinish is `join finish --all [--confirm <digest>]`.
func joinFinish(stdout, stderr io.Writer, sel repoSel, all bool, confirm string) int {
	fmt.Fprintln(stderr, "join finish: not implemented")
	return 1
}
