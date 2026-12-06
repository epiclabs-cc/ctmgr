package cmd

import "fmt"

// ExitError carries a process exit code through RunE to main.
type ExitError struct{ Code int }

func (e ExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }
