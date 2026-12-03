package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "import":
			if err := runImport(os.Args[2:]); err != nil {
				log.Fatal(err)
			}
			return
		default:
			log.Fatalf("Unknown command: %s", os.Args[1])
		}
	}

	port := envOr("PORT", "8080")
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatal("DATABASE_URL is required (e.g. postgres://user:pass@host:5432/db)")
	}
	readToken := os.Getenv("READ_TOKEN")
	writeToken := os.Getenv("WRITE_TOKEN")

	db, err := openDB(dsn)
	if err != nil {
		log.Fatalf("Failed to open database: %v", err)
	}
	defer db.Close()

	srv := NewServer(db, readToken, writeToken)
	// 読みを Kubernetes の ServiceAccount token(audience health-auto-export)でも受ける。
	// SA_READ_CALLERS="system:serviceaccount:<ns>:<sa>=名前,..."。空なら READ_TOKEN だけ
	if spec := os.Getenv("SA_READ_CALLERS"); spec != "" {
		callers, err := ParseSACallers(spec)
		if err != nil {
			log.Fatalf("SA_READ_CALLERS: %v", err)
		}
		keys, err := KubeKeySet()
		if err != nil {
			log.Fatalf("SA token の検証の準備ができない: %v", err)
		}
		if srv.readSA, err = NewSATokenVerifier("health-auto-export", callers, keys); err != nil {
			log.Fatal(err)
		}
	}
	addr := fmt.Sprintf(":%s", port)
	log.Printf("Starting server on %s", addr)
	log.Fatal(http.ListenAndServe(addr, srv.Handler()))
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
