#!/bin/sh
# Run from this directory via go generate.
set -eu
${MSGP_GENERATOR:-go run github.com/tinylib/msgp@v1.6.4} -file dto.go -o dto_gen.go -tests=false -io=false
python3 ../../../../../scripts/guard-cache-msgp.py dto_gen.go
gofmt -w dto_gen.go
