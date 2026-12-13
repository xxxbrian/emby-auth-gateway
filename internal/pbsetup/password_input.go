package pbsetup

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/spf13/cobra"
)

// PocketBase enables development mode automatically for temporary binaries.
// Its SQL logs include bound values, including the upstream password and token.
// These commands own the app until exit, so disable tracing before any writes.
func bootstrapForPasswordWrite(app core.App) error {
	if err := app.Bootstrap(); err != nil {
		return err
	}
	if app.IsDev() {
		for _, conn := range []dbx.Builder{app.ConcurrentDB(), app.NonconcurrentDB()} {
			db, ok := conn.(*dbx.DB)
			if !ok {
				return fmt.Errorf("cannot disable SQL logging for setup")
			}
			db.QueryLogFunc = nil
			db.ExecLogFunc = nil
		}
	}
	return nil
}

type passwordInput struct {
	name  string
	value string
	file  string
	stdin bool
}

func (p *passwordInput) bind(cmd *cobra.Command, name, description string) {
	p.name = name
	cmd.Flags().StringVar(&p.value, name, "", description)
	cmd.Flags().StringVar(&p.file, name+"-file", "", "Read the password from a single-line file")
	cmd.Flags().BoolVar(&p.stdin, name+"-stdin", false, "Read the password from standard input until EOF")
	cmd.MarkFlagsOneRequired(name, name+"-file", name+"-stdin")
	cmd.MarkFlagsMutuallyExclusive(name, name+"-file", name+"-stdin")
}

func (p *passwordInput) read(cmd *cobra.Command) (string, error) {
	if cmd.Flags().Changed(p.name) {
		return p.value, nil
	}
	if p.stdin {
		return readPasswordLine(cmd.InOrStdin())
	}
	if p.file == "" {
		return "", fmt.Errorf("provide --%s, --%s-file or --%s-stdin", p.name, p.name, p.name)
	}
	file, err := os.Open(p.file)
	if err != nil {
		return "", fmt.Errorf("cannot open --%s-file", p.name)
	}
	defer file.Close()
	return readPasswordLine(file)
}

func readPasswordLine(r io.Reader) (string, error) {
	const maxBytes = 64 << 10
	// Allow a trailing CRLF and read one extra byte to detect truncation.
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+3))
	if err != nil {
		return "", fmt.Errorf("cannot read password input")
	}
	password := string(data)
	if line, ok := strings.CutSuffix(password, "\n"); ok {
		password = strings.TrimSuffix(line, "\r")
	}
	if len(password) > maxBytes || password == "" || strings.ContainsAny(password, "\r\n") {
		return "", fmt.Errorf("password input must be one nonempty line of at most %d bytes", maxBytes)
	}
	return password, nil
}
