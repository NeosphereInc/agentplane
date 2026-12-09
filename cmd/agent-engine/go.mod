module github.com/NeosphereInc/agentplane/cmd/agent-engine

go 1.25.0

require (
	github.com/NeosphereInc/agentplane v0.0.0
	github.com/NeosphereInc/agentplane/host v0.0.0
	github.com/mark3labs/mcp-go v0.41.1
)

require (
	github.com/NeosphereInc/agentplane/mcptools v0.0.0 // indirect
	github.com/bahlo/generic-list-go v0.2.0 // indirect
	github.com/buger/jsonparser v1.1.1 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/invopop/jsonschema v0.13.0 // indirect
	github.com/mailru/easyjson v0.7.7 // indirect
	github.com/modelcontextprotocol/go-sdk v1.9.1 // indirect
	github.com/segmentio/asm v1.1.3 // indirect
	github.com/segmentio/encoding v0.5.4 // indirect
	github.com/spf13/cast v1.7.1 // indirect
	github.com/wk8/go-ordered-map/v2 v2.1.8 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	golang.org/x/oauth2 v0.36.0 // indirect
	golang.org/x/sys v0.41.0 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

replace github.com/NeosphereInc/agentplane => ../..

replace github.com/NeosphereInc/agentplane/mcptools => ../../mcptools

replace github.com/NeosphereInc/agentplane/host => ../../host
