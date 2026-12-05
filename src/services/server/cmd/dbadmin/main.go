// Tiny QA helper for the stock-UI local stack: creates/drops the isolated
// database the stack uses. Server/Connector never run this; it exists because
// the host's PostgreSQL is managed by Docker and the test user cannot `docker
// exec`. Uses the same pgx driver as the Server.
//
//	go run ./e2e/stock-ui/dbadmin -dsn "postgresql://..." -action create -name waystation_stock
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"regexp"

	"github.com/jackc/pgx/v5"
)

var namePattern = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

func main() {
	dsn := flag.String("dsn", "", "admin DSN (database must exist, e.g. postgres)")
	action := flag.String("action", "create", "create|drop")
	name := flag.String("name", "", "database name")
	flag.Parse()
	if *dsn == "" || *name == "" || !namePattern.MatchString(*name) {
		fmt.Fprintln(os.Stderr, "usage: dbadmin -dsn <admin-dsn> -action create|drop -name <db>")
		os.Exit(2)
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, *dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	defer conn.Close(ctx)
	var statement string
	switch *action {
	case "create":
		statement = fmt.Sprintf("CREATE DATABASE %s", *name)
	case "drop":
		statement = fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", *name)
	default:
		fmt.Fprintln(os.Stderr, "unknown action:", *action)
		os.Exit(2)
	}
	if _, err := conn.Exec(ctx, statement); err != nil {
		// CREATE DATABASE has no IF NOT EXISTS; an existing one is fine.
		if *action == "create" && regexp.MustCompile(`already exists`).MatchString(err.Error()) {
			fmt.Println("exists")
			return
		}
		fmt.Fprintln(os.Stderr, statement+":", err)
		os.Exit(1)
	}
	fmt.Println(*action + " " + *name)
}
