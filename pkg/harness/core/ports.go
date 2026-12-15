package core

import "context"

// 1. ModelClient provides streaming model transport.
// Standard implementations live in pkg/harness/provider/openai and pkg/harness/provider/ark.
type ModelClient interface {
	Stream(ctx context.Context, req ModelRequest, onDelta func(TextDelta) error) (ModelReply, error)
}

// CredentialFunc supplies provider API key and base URL per attempt without
// leaking tenant identity or environment-reading details into the kernel.
type CredentialFunc func(ctx context.Context) (apiKey string, baseURL string, err error)

// 2. RunStore persists conversation history, sub-agent turns, and binary blobs.
type RunStore interface {
	LoadHistory(ctx context.Context, sessionID string) ([]Record, error)
	Append(ctx context.Context, sessionID string, records ...Record) error

	LoadSubagentHistory(ctx context.Context, sessionID, subagentID string) (SubagentHistory, bool, error)
	SaveSubagentTurn(ctx context.Context, sessionID string, turn SubagentTurn) error

	PutBlob(ctx context.Context, meta BlobMeta, data []byte) (BlobRef, error)
	GetBlob(ctx context.Context, ref BlobRef) ([]byte, error)
}

// 3. Environment decouples standard tool semantics from host sandbox, path,
// skill mounting, and remote spill cache policies.
type Environment interface {
	ReadFile(ctx context.Context, req ReadFileReq) (ReadFileResp, error)
	WriteFile(ctx context.Context, req WriteFileReq) (WriteFileResp, error)
	EditFile(ctx context.Context, req EditFileReq) (EditFileResp, error)
	Glob(ctx context.Context, req GlobReq) (GlobResp, error)
	Grep(ctx context.Context, req GrepReq) (GrepResp, error)
	Exec(ctx context.Context, req ExecReq) (ExecResp, error)
	SaveSpill(ctx context.Context, req SpillReq) (SpilledOutput, error)
}

// 4. Observer receives structured execution lifecycle events synchronously.
// Implementations must update in-memory state without blocking; any network I/O
// should run asynchronously or with bounded background timeouts.
type Observer interface {
	Emit(ctx context.Context, ev Event)
}

// NopObserver discards all emitted events.
type NopObserver struct{}

func (NopObserver) Emit(context.Context, Event) {}

// ObserverFunc adapts a plain function to the Observer interface.
type ObserverFunc func(ctx context.Context, ev Event)

func (f ObserverFunc) Emit(ctx context.Context, ev Event) {
	if f != nil {
		f(ctx, ev)
	}
}

// 5. ToolHandler is the pluggable tool contract for both standard and host-specific tools.
type ToolHandler interface {
	Spec() ToolSpec
	Execute(ctx context.Context, call ToolCall, args map[string]any) (ToolResult, error)
}
