// Command fakegcloud stands in for gcloud in gcost's integration tests. It never touches the
// network. It appends every invocation to $FAKE_GCLOUD_DIR/log (one line, arguments joined by
// spaces) and answers from files in $FAKE_GCLOUD_DIR:
//
//	buckets/<name>.json   answer to `storage buckets describe gs://<name>`; buckets/<name>.err: fail with that stderr
//	objects/<name>.json   answer to `storage objects describe gs://<bucket>/<object>` (name: bucket_object with / as _)
//	config.json           answer to `config list --format=json` (default {})
//	exit                  exit code for any command gcost runs for the person (default 0)
//	sleep                 seconds to sleep in a person's command, after writing "started"; a
//	                      SIGTERM, SIGINT or SIGHUP is written to "signals" and ends it with 128+n
//
// Started as bq, it logs "bq <args>"; a `query --dry_run` answers bq-dryrun.json (bq-dryrun.err:
// fail with that stderr).
//
// Started as gsutil (a link named gsutil), it logs "gsutil <args>". `version` prints a line;
// `cat-stdin` copies stdin to stdout; a `cp -` (a source on stdin) saves stdin to "stdin".
package main

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	dir := os.Getenv("FAKE_GCLOUD_DIR")
	if dir == "" {
		fmt.Fprintln(os.Stderr, "fakegcloud: FAKE_GCLOUD_DIR not set")
		os.Exit(2)
	}
	args := os.Args[1:]
	raw := strings.Join(args, " ")
	line := raw
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	if name == "gsutil" || name == "bq" {
		line = name + " " + line
	}
	if f, err := os.OpenFile(filepath.Join(dir, "log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintln(f, line)
		f.Close()
	}
	answer := func(path, fallback string) {
		if b, err := os.ReadFile(filepath.Join(dir, path)); err == nil {
			os.Stdout.Write(b)
			os.Exit(0)
		}
		if e, err := os.ReadFile(filepath.Join(dir, strings.TrimSuffix(path, ".json")+".err")); err == nil {
			os.Stderr.Write(e)
			os.Exit(1)
		}
		if fallback != "" {
			fmt.Print(fallback)
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "ERROR: (gcloud) HTTPError 404: %s not found\n", line)
		os.Exit(1)
	}
	switch {
	case name == "bq" && strings.Contains(" "+raw+" ", " --dry_run "):
		answer("bq-dryrun.json", "")
	case strings.HasPrefix(line, "config list"):
		answer("config.json", "{}")
	case strings.HasPrefix(line, "auth print-access-token"):
		fmt.Println("fake-token")
		return
	case strings.HasPrefix(line, "storage buckets describe gs://"):
		answer("buckets/"+strings.TrimPrefix(args[3], "gs://")+".json", "")
	case strings.HasPrefix(line, "storage objects describe gs://"):
		answer("objects/"+strings.ReplaceAll(strings.TrimPrefix(args[3], "gs://"), "/", "_")+".json", "")
	}
	switch {
	case raw == "version":
		fmt.Println("Google Cloud SDK (fake)")
	case raw == "cat-stdin":
		io.Copy(os.Stdout, os.Stdin)
	}
	for i, a := range args {
		if a == "-" && i > 0 && args[i-1] != "-" && strings.Contains(" "+raw+" ", " cp ") {
			b, _ := io.ReadAll(os.Stdin)
			os.WriteFile(filepath.Join(dir, "stdin"), b, 0o600)
			break
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "sleep")); err == nil {
		n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
		os.WriteFile(filepath.Join(dir, "started"), []byte(fmt.Sprint(os.Getpid())), 0o600)
		select {
		case s := <-sigs:
			if f, err := os.OpenFile(filepath.Join(dir, "signals"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				fmt.Fprintln(f, s)
				f.Close()
			}
			os.Exit(128 + int(s.(syscall.Signal)))
		case <-time.After(time.Duration(n) * time.Second):
		}
	}
	code := 0
	if b, err := os.ReadFile(filepath.Join(dir, "exit")); err == nil {
		code, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	os.Exit(code)
}
