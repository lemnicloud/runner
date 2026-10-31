// hello is a tiny statically linked web service for testing angelcloud deploys on the
// `none` runtime. Like any twelve-factor app, it takes its settings from the environment.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
)

const version = "v3"

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "3000"
	}

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"hello":    "from a FreeBSD jail",
			"version":  version,
			"greeting": os.Getenv("GREETING"),
			"service":  os.Getenv("ANGEL_SERVICE_NAME"),
			"release":  os.Getenv("ANGEL_RELEASE_VERSION"),
			"cell":     os.Getenv("ANGEL_CELL_SLOT") + "/" + os.Getenv("ANGEL_CELL_ID"),
			// Proves secrets arrive without echoing them.
			"has_api_token": os.Getenv("API_TOKEN") != "",
		})
	})
	http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })

	log.Printf("listening on :%s", port)
	log.Fatal(http.ListenAndServe(":"+port, nil))
}
