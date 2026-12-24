// Command fakegcloud stands in for gcloud in gcost's integration tests. It never touches the
// network. It appends every invocation to $FAKE_GCLOUD_DIR/log (one line, arguments joined by
// spaces) and answers from files in $FAKE_GCLOUD_DIR:
//
//	buckets/<name>.json   answer to `storage buckets describe gs://<name>`; buckets/<name>.err: fail with that stderr
//	objects/<name>.json   answer to `storage objects describe gs://<bucket>/<object>` (name: bucket_object with / as _)
//	config.json           answer to `config list --format=json` (default {})
//	exit                  exit code for any command gcost runs for the person (default 0)
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func main() {
	dir := os.Getenv("FAKE_GCLOUD_DIR")
	if dir == "" {
		fmt.Fprintln(os.Stderr, "fakegcloud: FAKE_GCLOUD_DIR not set")
		os.Exit(2)
	}
	args := os.Args[1:]
	line := strings.Join(args, " ")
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
	code := 0
	if b, err := os.ReadFile(filepath.Join(dir, "exit")); err == nil {
		code, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	os.Exit(code)
}
