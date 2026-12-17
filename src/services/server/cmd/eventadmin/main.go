package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"waystation.dev/server/internal"
)

// eventadmin is a small operational helper for the windowed session log.
//
//	eventadmin -dsn <url> -action stats [-session <id>]
//	eventadmin -dsn <url> -action gc [-idle 72h] [-apply]
func main() {
	dsn := flag.String("dsn", "", "PostgreSQL DSN (required)")
	action := flag.String("action", "stats", "stats|gc")
	session := flag.String("session", "", "session id for stats")
	idle := flag.Duration("idle", 72*time.Hour, "idle retention for gc candidates")
	apply := flag.Bool("apply", false, "actually drop candidate logs (default dry-run)")
	limit := flag.Int("limit", 200, "candidate limit")
	flag.Parse()
	if *dsn == "" {
		fmt.Fprintln(os.Stderr, "usage: eventadmin -dsn <url> -action stats|gc")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := internal.OpenDB(ctx, *dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	defer pool.Close()
	store := internal.NewStore(pool)
	switch *action {
	case "stats":
		bytes, err := store.EventBytes(ctx)
		if err != nil {
			fmt.Fprintln(os.Stderr, "size:", err)
			os.Exit(1)
		}
		fmt.Printf("retained_event_bytes=%d\n", bytes)
		if *session != "" {
			events, size, err := store.SessionWindowStats(ctx, *session)
			if err != nil {
				fmt.Fprintln(os.Stderr, "session:", err)
				os.Exit(1)
			}
			fmt.Printf("session=%s events=%d bytes=%d\n", *session, events, size)
		}
	case "gc":
		cutoff := time.Now().UTC().Add(-*idle)
		candidates, err := store.EventGCCandidates(ctx, cutoff, *limit)
		if err != nil {
			fmt.Fprintln(os.Stderr, "candidates:", err)
			os.Exit(1)
		}
		fmt.Printf("candidates=%d idle=%s apply=%v\n", len(candidates), idle.String(), *apply)
		for _, id := range candidates {
			fmt.Println(id)
		}
		if !*apply {
			return
		}
		dropped := 0
		for _, id := range candidates {
			ok, err := store.DropSessionDetails(ctx, id, cutoff)
			if err != nil {
				fmt.Fprintf(os.Stderr, "drop %s: %v\n", id, err)
				continue
			}
			if ok {
				dropped++
			}
		}
		fmt.Printf("dropped=%d\n", dropped)
	default:
		fmt.Fprintln(os.Stderr, "unknown action:", *action)
		os.Exit(2)
	}
}
