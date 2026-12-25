package facts

import "fmt"

// Fake is a Source for tests: no gcloud, no network.
type Fake struct {
	Buckets   map[string]*Bucket
	BucketErr map[string]error
	CountsErr error
	Count     map[string][3]int64 // objects, bytes, soft-deleted
	AsOf      string
	Objects   map[string]*Object
	ObjectErr error
	LocalSet  *Local
	Props     map[string]string
	TF        map[string]*Bucket
	Calls     []string
	DryRuns   map[string]*DryRun // by query text
	BQArgs    [][]string         // every bq argument list gcost asked for
	DryRunErr error
}

// ErrDenied is a permission-denied lookup.
func ErrDenied(perm string) error {
	return &LookupError{Kind: Denied, Permission: perm, Msg: "HTTP 403: does not have " + perm + " access"}
}

// ErrNoGcloud is what a machine without gcloud returns.
var ErrNoGcloud = &LookupError{Kind: NoGcloud, Msg: "gcloud is not installed or not on PATH"}

func (f *Fake) Bucket(name string) (*Bucket, error) {
	f.Calls = append(f.Calls, "bucket "+name)
	if err := f.BucketErr[name]; err != nil {
		return nil, err
	}
	b, ok := f.Buckets[name]
	if !ok {
		return nil, &LookupError{Kind: NotFound, Msg: "404 " + name}
	}
	c := *b
	return &c, nil
}

func (f *Fake) Counts(b *Bucket) error {
	f.Calls = append(f.Calls, "counts "+b.Name)
	if f.CountsErr != nil {
		return f.CountsErr
	}
	c, ok := f.Count[b.Name]
	if !ok {
		return &LookupError{Kind: NoData, Msg: "no points"}
	}
	b.Objects, b.Bytes, b.SoftDeleted, b.CountsAsOf = c[0], c[1], c[2], f.AsOf
	return nil
}

func (f *Fake) Terraform(name string) *Bucket {
	if b, ok := f.TF[name]; ok {
		c := *b
		return &c
	}
	return nil
}

func (f *Fake) Object(u string) (*Object, error) {
	f.Calls = append(f.Calls, "object "+u)
	if f.ObjectErr != nil {
		return nil, f.ObjectErr
	}
	if o, ok := f.Objects[u]; ok {
		return o, nil
	}
	return nil, fmt.Errorf("404 %s", u)
}

func (f *Fake) Local(paths []string, recursive bool) (*Local, error) {
	if f.LocalSet != nil {
		return f.LocalSet, nil
	}
	return WalkLocal(paths, recursive)
}

func (f *Fake) Gcloud() map[string]string {
	if f.Props == nil {
		return map[string]string{}
	}
	return f.Props
}
