PROTOC_VERSION := 36.2

SHA = $(shell go run github.com/kellegous/glue/build/info --format="{{.SHA}}")
BUILD_NAME = $(shell go run github.com/kellegous/glue/build/info --format="{{.Name}}")

GO_MOD := $(shell go list -m)

ASSETS := \
	internal/ui/assets/index.html

BE_PROTOS := \
	reader.pb.go \
	reader_connect/reader.connect.go

FE_PROTOS := \
	ui/src/gen/reader_pb.ts

GENERATED := $(BE_PROTOS) $(ASSETS)

.PHONY: all ALL clean develop nuke test lint fmt validate

.PRECIOUS: $(BE_PROTOS)

all ALL: bin/reader

develop: bin/reader
	bin/reader server --dev-mode=.:4041

test: $(GENERATED)
	go test ./internal/...

lint: $(GENERATED)
	go tool -modfile=tools.mod golangci-lint run

fmt: $(GENERATED)
	find . -path './node_modules' -prune -o -type f -name '*.go' \
		-exec go tool -modfile=tools.mod goimports -local $(GO_MOD) -w {} +

validate: test lint fmt

clean:
	rm -rf bin internal/ui/assets

nuke: clean
	rm -rf node_modules

bin/%: cmd/%/main.go $(BE_PROTOS) $(ASSETS) $(shell find internal -name '*.go')
	go build -o $@ ./cmd/$*

bin/protoc:
	etc/download-protoc $(PROTOC_VERSION)

bin/protoc-gen-go: go.mod go.sum
	go build -o $@ google.golang.org/protobuf/cmd/protoc-gen-go

bin/protoc-gen-connect-go: go.mod go.sum
	go build -o $@ connectrpc.com/connect/cmd/protoc-gen-connect-go

%.pb.go: %.proto bin/protoc-gen-go bin/protoc
	bin/protoc --proto_path=. \
		--plugin=protoc-gen-go=bin/protoc-gen-go \
		--go_out=. \
		--go_opt=module=$(GO_MOD) \
		$<

reader_connect/reader.connect.go: reader.proto bin/protoc-gen-connect-go bin/protoc
	bin/protoc --proto_path=. \
		--plugin=protoc-gen-connect-go=bin/protoc-gen-connect-go \
		--connect-go_out=. \
		--connect-go_opt=module=$(GO_MOD) \
		--connect-go_opt=package_suffix=_connect \
		$<

ui/src/gen/%_pb.ts: %.proto node_modules/.build bin/protoc
	mkdir -p $(dir $@)
	bin/protoc --proto_path=. \
		--plugin=protoc-gen-es=$(CURDIR)/etc/protoc-gen-es \
		--es_out=ui/src/gen \
		--es_opt=target=ts \
		$<

node_modules/.build:
	bun install
	touch $@

internal/ui/assets/index.html: node_modules/.build $(FE_PROTOS) $(shell find ui -type f)
	SHA="$(SHA)" BUILD_NAME="$(BUILD_NAME)" bun run build
