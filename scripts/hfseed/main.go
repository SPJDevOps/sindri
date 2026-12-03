// Command hfseed commits a small model into a hosted Hugging Face repository
// through registry.CommitHF, the same call the upload routes will make. It
// exists for scripts/huggingface-gate.sh: until uploads are served (SIN-130)
// there is no other way to put hosted content in. Run it against a stopped or
// running server's database and storage directory.
//
// It writes straight into a database and a storage directory, so it refuses to
// run unless it is told it is on a development or test setup (-dev) and the
// database is on this machine. It cannot reach S3 storage at all: it takes a
// filesystem directory only.
//
//	go run ./scripts/hfseed -dev -database "$URL" -data "$DIR" -repo internal-models -id acme/widget
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"net/url"
	"os"

	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/storage/fsstore"
)

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "hfseed:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	var (
		databaseURL = flag.String("database", "", "Postgres URL of the server's database")
		dataDir     = flag.String("data", "", "the server's filesystem storage directory")
		repo        = flag.String("repo", "", "hosted Hugging Face repository to commit into")
		id          = flag.String("id", "", "model id, <namespace>/<name>")
		dev         = flag.Bool("dev", false, "confirm this is a development or test setup")
	)
	flag.Parse()
	if !*dev {
		return fmt.Errorf("refusing to write into a database without -dev: this tool is for development and test setups")
	}
	if *databaseURL == "" || *dataDir == "" || *repo == "" || *id == "" {
		return fmt.Errorf("-database, -data, -repo and -id are all required")
	}
	if err := requireLocal(*databaseURL); err != nil {
		return err
	}
	database, err := db.Open(ctx, db.Options{URL: *databaseURL})
	if err != nil {
		return fmt.Errorf("opening the database: %w", err)
	}
	defer database.Close()
	blobs, err := fsstore.New(*dataDir)
	if err != nil {
		return fmt.Errorf("opening storage: %w", err)
	}
	store := cas.New(blobs, cas.WithReserver(db.NewBlobReserver(database, "filesystem")))
	reg := registry.New(database, store, "filesystem")

	weights := bytes.Repeat([]byte("hosted-weights-"), 4096) // 60 KiB, stored as an LFS file
	res, err := reg.CommitHF(ctx, registry.CommitHFParams{
		Repo: *repo, Kind: model.HFModels, ID: *id, Actor: "hfseed", Message: "seed",
		Put: []registry.HFPut{
			{Path: "config.json", Body: bytes.NewReader([]byte(`{"hosted":true}`)), Size: 15},
			{Path: "weights.bin", Body: bytes.NewReader(weights), Size: int64(len(weights)), LFS: true},
		},
	})
	if err != nil {
		return fmt.Errorf("committing: %w", err)
	}
	fmt.Println(res.Commit)
	return nil
}

// requireLocal refuses a database that is not on this machine.
func requireLocal(databaseURL string) error {
	u, err := url.Parse(databaseURL)
	if err != nil {
		return fmt.Errorf("the database URL does not parse")
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return nil
	}
	return fmt.Errorf("refusing a database that is not on localhost")
}
