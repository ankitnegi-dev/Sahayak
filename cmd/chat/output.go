package main

import "fmt"

// printLine writes one line of user-facing chat output.
func printLine(format string, args ...any) {
	fmt.Printf(format+"\n", args...) //nolint:forbidigo // user-facing chat output
}

// printPrompt writes the chat prompt.
func printPrompt() {
	fmt.Print("> ") //nolint:forbidigo // user-facing chat prompt
}

// printError writes a chat error.
func printError(err error) {
	fmt.Printf("ERROR: %v\n", err) //nolint:forbidigo // user-facing chat error
}
