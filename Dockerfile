FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /out/trilium-mcp .

FROM alpine:3.20 AS runtime
LABEL io.modelcontextprotocol.server.name="io.github.gonzalesMK/trilium-mcp"
LABEL org.opencontainers.image.source="https://github.com/gonzalesMK/trilium-mcp"
LABEL org.opencontainers.image.description="MCP server that lets AI agents read/write a self-hosted TriliumNext KB over ETAPI."
LABEL org.opencontainers.image.licenses="MIT"
RUN apk add --no-cache ca-certificates
COPY --from=build /out/trilium-mcp /usr/local/bin/trilium-mcp
COPY LICENSE THIRD_PARTY_NOTICES.md /usr/share/doc/trilium-mcp/
ENTRYPOINT ["/usr/local/bin/trilium-mcp"]
