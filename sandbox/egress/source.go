package egress

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
)

//go:embed proxy.go
var proxySource []byte

//go:embed egressd/main.go
var mainSource []byte

// BuilderImage compiles the sidecar. It is pinned by digest: the image that
// builds the code which polices the sandbox's way out is not a moving tag.
const BuilderImage = "golang:1.26-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd"

const dockerfile = `FROM ` + BuilderImage + ` AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 GOFLAGS=-mod=mod go build -trimpath -ldflags "-s -w" -o /egressd ./sandbox/egress/egressd
FROM scratch
COPY --from=build /egressd /egressd
USER 65534:65534
ENTRYPOINT ["/egressd"]
`

// files are the build context: a module with the same path as this one, so
// egressd's import resolves, holding only the proxy and its command.
func files() []struct {
	name string
	body []byte
} {
	return []struct {
		name string
		body []byte
	}{
		{"Dockerfile", []byte(dockerfile)},
		{"go.mod", []byte("module github.com/emersonjoe/trilha-runner\n\ngo 1.22\n")},
		{"sandbox/egress/proxy.go", proxySource},
		{"sandbox/egress/egressd/main.go", mainSource},
	}
}

// Context answers the tar stream `docker build -` reads.
func Context() ([]byte, error) {
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	for _, file := range files() {
		if err := writer.WriteHeader(&tar.Header{Name: file.name, Mode: 0o644, Size: int64(len(file.body))}); err != nil {
			return nil, err
		}
		if _, err := writer.Write(file.body); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

// Image is the sidecar's tag: the hash of its build context, so a runner
// whose proxy changed builds a new image instead of reusing an old one.
func Image() string {
	sum := sha256.New()
	for _, file := range files() {
		sum.Write([]byte(file.name))
		sum.Write([]byte{0})
		sum.Write(file.body)
		sum.Write([]byte{0})
	}
	return "trilha-runner-egress:" + hex.EncodeToString(sum.Sum(nil))[:16]
}
