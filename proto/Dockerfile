# Regenerates internal/agentpb from proto/agent/v1/agent.proto without the Buf
# registry: buf compiles the proto itself and runs the two generator plugins
# locally, pinned to the versions the committed files were produced with. Run
# generate.sh rather than using this directly.
FROM bufbuild/buf:1.76.0 AS buf

FROM golang:1.27 AS gen
COPY --from=buf /usr/local/bin/buf /usr/local/bin/buf
RUN GOBIN=/usr/local/bin go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.5 \
 && GOBIN=/usr/local/bin go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2
WORKDIR /w
# The module root is this directory, so the proto's import path is agent/v1/agent.proto.
COPY agent agent
RUN printf 'version: v2\nmodules:\n  - path: .\n' > buf.yaml \
 && printf 'version: v2\nplugins:\n  - local: protoc-gen-go\n    out: /out\n    opt: [module=epochd]\n  - local: protoc-gen-go-grpc\n    out: /out\n    opt: [module=epochd]\n' > buf.gen.yaml \
 && buf generate

# For the test that the committed files are current.
COPY Dockerfile .
RUN cp agent/v1/agent.proto Dockerfile /out/internal/agentpb/ \
 && cd /out/internal/agentpb \
 && sha256sum agent.proto Dockerfile agent.pb.go agent_grpc.pb.go > agent.sha256 \
 && rm agent.proto Dockerfile

FROM scratch AS artifact
COPY --from=gen /out/ /
