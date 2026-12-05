package internal

import (
	"context"
	"flag"
	"fmt"
	"io"
	"time"
)

const registrationCLIUsage = `Usage:
  waystation-server registration-code create [--count N] [--ttl 168h] [--note text]
  waystation-server registration-code list [--limit N]

create prints the generated codes once; only their hashes are stored, so a
lost code cannot be recovered. ttl 0 means the code never expires.`

// RunRegistrationCodeCLI implements the operator-facing invite-code commands.
// It shares the server configuration and database so the same environment that
// runs the Server also mints codes.
func RunRegistrationCodeCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, registrationCLIUsage)
		return 2
	}
	cfg, err := LoadConfig()
	if err != nil {
		fmt.Fprintln(stderr, "configuration:", err)
		return 1
	}
	pool, err := OpenDB(ctx, cfg.DBURL)
	if err != nil {
		fmt.Fprintln(stderr, "database:", err)
		return 1
	}
	defer pool.Close()
	if err := Migrate(ctx, pool); err != nil {
		fmt.Fprintln(stderr, "migrations:", err)
		return 1
	}
	store := NewStore(pool)

	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("registration-code create", flag.ContinueOnError)
		fs.SetOutput(stderr)
		count := fs.Int("count", 1, "number of codes to create")
		ttl := fs.Duration("ttl", 7*24*time.Hour, "how long the codes stay valid (0 = never expires)")
		note := fs.String("note", "", "operator note stored with the code")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		if *count < 1 || *count > 500 {
			fmt.Fprintln(stderr, "--count must be between 1 and 500")
			return 2
		}
		for i := 0; i < *count; i++ {
			code, err := NewRegistrationCode()
			if err != nil {
				fmt.Fprintln(stderr, "generate code:", err)
				return 1
			}
			var expiresAt *time.Time
			if *ttl > 0 {
				expires := time.Now().Add(*ttl).UTC()
				expiresAt = &expires
			}
			if _, err := store.CreateRegistrationCode(ctx, HashToken(NormalizeRegistrationCode(code)), *note, expiresAt); err != nil {
				fmt.Fprintln(stderr, "store code:", err)
				return 1
			}
			fmt.Fprintln(stdout, code)
		}
		return 0
	case "list":
		fs := flag.NewFlagSet("registration-code list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		limit := fs.Int("limit", 100, "number of codes to show")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		codes, err := store.ListRegistrationCodes(ctx, *limit)
		if err != nil {
			fmt.Fprintln(stderr, "list codes:", err)
			return 1
		}
		for _, code := range codes {
			state := "unused"
			if code.UsedAt != nil {
				state = "used " + code.UsedAt.UTC().Format(time.RFC3339)
			}
			expires := "never"
			if code.ExpiresAt != nil {
				expires = code.ExpiresAt.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(stdout, "%s\t%s\texpires=%s\t%s\t%s\n", code.ID, state, expires, code.CreatedAt.UTC().Format(time.RFC3339), code.Note)
		}
		return 0
	default:
		fmt.Fprintln(stderr, registrationCLIUsage)
		return 2
	}
}
