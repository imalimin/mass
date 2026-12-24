mkdir -p dist

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 sh scripts/go.sh build -trimpath -ldflags="-s -w" -o dist/mass-bench-linux-amd64 ./cmd/mass-bench
