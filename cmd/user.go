package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/store"
)

var (
	userAddAdmin         bool
	userAddPasswordStdin bool
)

// userCmd is the dashboard-user management group (ADR-0013): the admin
// bootstrap and its bookkeeping. User management NEVER goes through the
// browser — the CLI is the only way to create and remove users.
var userCmd = &cobra.Command{
	Use:   "user",
	Short: "Manage ctmgr dashboard users (the daemon's auth bootstrap)",
}

var userAddCmd = &cobra.Command{
	Use:   "add <username>",
	Short: "Create a dashboard user (add --admin to bootstrap the first admin)",
	Long: `Create a dashboard user. The password is read interactively
(hidden input, asked twice) or from stdin with --password-stdin (for
scripting). Usernames are 1–32 characters: a lowercase letter first, then
lowercase letters, digits, underscore, or dash (case is normalized to
lowercase). The daemon refuses to start until at least one admin exists.`,
	Args: cobra.ExactArgs(1),
	RunE: func(c *cobra.Command, args []string) error {
		return runUserAdd(c.Context(), cfgFile, args[0], userAddAdmin, userAddPasswordStdin, os.Stdin, os.Stdout)
	},
}

var userListCmd = &cobra.Command{
	Use:   "list",
	Short: "List dashboard users",
	Args:  cobra.NoArgs,
	RunE: func(c *cobra.Command, _ []string) error {
		return runUserList(c.Context(), cfgFile, os.Stdout)
	},
}

var userRemoveCmd = &cobra.Command{
	Use:   "remove <username>",
	Short: "Remove a dashboard user (the last admin cannot be removed)",
	Args:  cobra.ExactArgs(1),
	RunE: func(c *cobra.Command, args []string) error {
		return runUserRemove(c.Context(), cfgFile, args[0], os.Stdout)
	},
}

// openStore resolves the config path, reads the serve section LENIENTLY
// (ADR-0013: user management must work before the hosts are fully
// configured — a missing or empty config file yields the serve defaults),
// and opens the store.
func openStore(flagPath string) (*store.Store, error) {
	path, err := resolveConfigPath(flagPath)
	if err != nil {
		return nil, err
	}
	serve, err := config.LoadServe(path)
	if err != nil {
		return nil, fmt.Errorf("load serve config: %w", err)
	}
	s, err := store.Open(serve.DB)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	return s, nil
}

// runUserAdd creates one user. Thin by design (ADR-0001): all rules live
// in internal/store (charset, minimum length, hashing, last-admin
// protection). The password comes from stdin (trimmed of one trailing
// newline, for `... | ctmgr user add x --password-stdin`) or, when stdin
// is a terminal, from a hidden-input prompt asked twice.
func runUserAdd(ctx context.Context, flagPath, username string, admin, passwordStdin bool, in io.Reader, out io.Writer) error {
	var password string
	if passwordStdin {
		b, err := io.ReadAll(in)
		if err != nil {
			return fmt.Errorf("read password from stdin: %w", err)
		}
		// Strip exactly one trailing end-of-line: the pipe is the transport,
		// not part of the password.
		password = strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	} else {
		var err error
		password, err = promptPasswordTwice(username)
		if err != nil {
			return err
		}
	}

	s, err := openStore(flagPath)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()

	u, err := s.CreateUser(ctx, username, password, admin)
	if err != nil {
		return err
	}
	role := "user"
	if admin {
		role = "admin"
	}
	_, err = fmt.Fprintf(out, "✓ %s created (%s)\n", u.Username, role)
	return err
}

// promptPasswordTwice reads a password interactively with hidden input and
// a confirmation read. Non-terminal stdin is an actionable error pointing
// at --password-stdin.
func promptPasswordTwice(username string) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", fmt.Errorf("stdin is not a terminal, so the interactive password prompt cannot run; use --password-stdin to read the password from a pipe, e.g.: printf '%%s\\n' \"$PASSWORD\" | ctmgr user add %s --password-stdin", username)
	}
	_, _ = fmt.Fprintf(os.Stderr, "Password for %s: ", username)
	first, err := term.ReadPassword(fd)
	if err != nil {
		return "", fmt.Errorf("read password: %w", err)
	}
	fmt.Fprintln(os.Stderr)
	_, _ = fmt.Fprint(os.Stderr, "Confirm password: ")
	second, err := term.ReadPassword(fd)
	if err != nil {
		return "", fmt.Errorf("read password confirmation: %w", err)
	}
	fmt.Fprintln(os.Stderr)
	if string(first) != string(second) {
		return "", fmt.Errorf("passwords do not match; nothing was created")
	}
	return string(first), nil
}

// runUserList prints the users table.
func runUserList(ctx context.Context, flagPath string, out io.Writer) error {
	s, err := openStore(flagPath)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()

	users, err := s.ListUsers(ctx)
	if err != nil {
		return err
	}
	if len(users) == 0 {
		_, err := fmt.Fprintln(out, "no users yet — create the first (an admin) with: ctmgr user add <username> --admin")
		return err
	}
	_, _ = fmt.Fprintln(out, "USERNAME  ADMIN  CREATED")
	for _, u := range users {
		admin := "no"
		if u.IsAdmin {
			admin = "yes"
		}
		if _, err := fmt.Fprintf(out, "%-8s  %-5s  %s\n", u.Username, admin, u.CreatedAt.Format("2006-01-02 15:04")); err != nil {
			return err
		}
	}
	return nil
}

// runUserRemove deletes one user. The last-admin protection lives in
// internal/store; its actionable error propagates unchanged.
func runUserRemove(ctx context.Context, flagPath, username string, out io.Writer) error {
	s, err := openStore(flagPath)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()

	// Resolve first: a friendly "no such user" beats a silent delete that
	// did nothing.
	if _, err := s.GetUserByUsername(ctx, username); err != nil {
		return err
	}
	if err := s.RemoveUser(ctx, username); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "✓ %s removed\n", strings.ToLower(username))
	return err
}

func init() {
	rootCmd.AddCommand(userCmd)
	userCmd.AddCommand(userAddCmd, userListCmd, userRemoveCmd)
	userAddCmd.Flags().BoolVar(&userAddAdmin, "admin", false,
		"create the user as an admin (at least one admin must exist for ctmgr serve to start)")
	userAddCmd.Flags().BoolVar(&userAddPasswordStdin, "password-stdin", false,
		"read the password from stdin (one trailing newline stripped) instead of prompting; for scripting")
}
