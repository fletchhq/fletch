// Command seed creates the TFB tables in the database at $TFB_DSN and fills
// them with the official rows.
package main

import (
	"context"
	"log"
	"os"

	"github.com/fletchhq/fletch/bench/techempower/tfb"
)

func main() {
	if err := tfb.Seed(context.Background(), os.Getenv("TFB_DSN")); err != nil {
		log.Fatal(err)
	}
}
