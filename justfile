set positional-arguments

default:
    @just --list

# Build bin/multimodel. Put bin/ first on PATH to run this build as `multimodel`.
build:
    go build -o bin/multimodel .

# Build bin/multimodel and print the line putting it first on PATH: eval "$(just dev-path)"
dev-path: build
    @echo 'export PATH="{{justfile_directory()}}/bin:$PATH"'

# Install this checkout's build as the everyday multimodel, in ~/.local/bin.
install:
    mkdir -p ~/.local/bin
    go build -o ~/.local/bin/multimodel .

test:
    go test ./...

# gofmt, vet, and tests.
check:
    @test -z "$(gofmt -l .)" || { gofmt -l .; echo "gofmt: files need formatting"; exit 1; }
    go vet ./...
    go test ./...
