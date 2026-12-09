// Package sandboxdriver attaches sandbox MCP file tools to existing workspaces.
// The host selects the workspace by ID. A local directory is confined by an
// os.Root and uses the host process's filesystem identity. A cloud attachment
// requires an explicit "/" grant for an entire dedicated guest. Paths are
// relative to that guest's filesystem root and operations use the provider
// file service's identity. A cloud directory inside a guest cannot serve as
// the grant boundary. Each file operation accepts up to 8 MiB of UTF-8 text.
//
// The host selects Runtime with RUNTIME_API_KEY, E2B with E2B_API_KEY, or
// Vercel with VERCEL_OIDC_TOKEN or VERCEL_TOKEN. The latter also requires
// VERCEL_TEAM_ID and VERCEL_PROJECT_ID. An empty credential reference selects
// a local directory. By default local contents use authenticated encryption
// with an account-private key per workspace. OpenLocal lets the host select
// the key directory. Managed cloud attachments rely on provider encryption.
//
// The host assigns one dedicated cloud sandbox per workspace. To share files,
// pass the same open Workspace to each agent's mcptools.NewSandboxServer and
// choose a read/write grant for each binding. Use distinct guest IDs to isolate
// workspaces. Keep provider credentials on the host and supply each agent with
// its own MCP connection. Close the workspace after every binding has finished.
package sandboxdriver
