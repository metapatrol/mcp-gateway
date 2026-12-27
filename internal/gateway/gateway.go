// Package gateway is the data plane: one MCP endpoint in front of every
// registered backend, serving each caller exactly the tools its grants allow.
//
// # Protocol
//
// Agents speak MCP 2026-07-28 to the gateway, or one of the Streamable HTTP
// versions before it, back to 2025-03-26. 2026-07-28 has no sessions: each
// request carries its own identity and is answered on its own, which is what
// lets any number of replicas stand behind one Service without pinning a
// client to one of them. The older versions make sessions optional, and the
// gateway serves them without: every request on a session of its own that ends
// with it, and change notifications on a GET stream that the token alone ties
// to a subject. Older than that, HTTP+SSE, needs sessions and is refused.
//
// # Shape
//
// The gateway keeps one MCP server per subject. Every request of a subject is
// served by it, and its tool list is kept equal to what the subject's grants
// resolve to against the catalogs currently usable. When either side changes —
// a grant is edited, a backend publishes a new catalog, a backend has been down
// too long — the list is recomputed, and the SDK tells every subscriptions/listen
// stream the subject holds open that its tools changed.
//
// # Enforcement
//
// The tool list is what an agent is shown, and it is not what authorises a
// call. Every tools/call is decided again, at the moment it arrives, against
// the current policy snapshot and the subject of the token that carried the
// request. A tool that was listed a minute ago and has since been revoked is
// refused, and a refusal looks exactly like a tool that does not exist.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"forgejo.metapatrol.local/platform/mcp-gateway/internal/auth"
	"forgejo.metapatrol.local/platform/mcp-gateway/internal/credentials"
	"forgejo.metapatrol.local/platform/mcp-gateway/internal/discovery"
	"forgejo.metapatrol.local/platform/mcp-gateway/internal/metrics"
	"forgejo.metapatrol.local/platform/mcp-gateway/internal/policy"
	"forgejo.metapatrol.local/platform/mcp-gateway/internal/tracing"
)

// Options configures a Gateway.
type Options struct {
	// Registry holds the backends and their catalogs.
	Registry *discovery.Registry

	// Implementation is how the gateway introduces itself to agents.
	Implementation *mcp.Implementation

	// Instructions, if set, are sent to agents when they start, ahead of the
	// instructions of the backends they reach.
	Instructions string

	// CatalogMaxAge is how long the tools of a backend whose discovery keeps
	// failing are still offered. Within it a blip goes unnoticed by agents;
	// past it the tools disappear from their lists, rather than staying
	// visible and failing on every call. Defaults to 5m.
	CatalogMaxAge time.Duration

	// CallTimeout bounds a forwarded tool call. Defaults to 5m.
	CallTimeout time.Duration

	// IdleServerTTL is how long the per-subject server of a subject that sends
	// no requests, and holds no listen stream open, is kept. Defaults to 10m.
	IdleServerTTL time.Duration

	// Logger receives audit records and the gateway's own logging.
	Logger logr.Logger
}

func (o Options) withDefaults() Options {
	if o.Implementation == nil {
		o.Implementation = &mcp.Implementation{Name: "mcp-gateway"}
	}
	if o.CatalogMaxAge <= 0 {
		o.CatalogMaxAge = 5 * time.Minute
	}
	if o.CallTimeout <= 0 {
		o.CallTimeout = 5 * time.Minute
	}
	if o.IdleServerTTL <= 0 {
		o.IdleServerTTL = 10 * time.Minute
	}
	return o
}

// Gateway serves the aggregated, filtered MCP endpoint.
type Gateway struct {
	opts Options
	log  logr.Logger

	policy       atomic.Pointer[policy.Snapshot]
	policyLoaded atomic.Bool

	mu       sync.Mutex
	subjects map[string]*subjectServer

	wake chan struct{}
}

// subjectServer is the MCP server of one subject and what is registered on it.
type subjectServer struct {
	server   *mcp.Server
	tools    map[string]exposed
	lastUsed time.Time
	// streams are the GET streams agents of the session-based versions hold
	// open to hear that the tools changed. The SDK knows nothing of them.
	streams map[chan struct{}]struct{}
}

// exposed is one tool registered on a subject's server. tool is the catalog's
// own pointer, which is how a re-sync tells an unchanged tool from a changed
// one without comparing schemas.
type exposed struct {
	ref  policy.ToolRef
	tool *mcp.Tool
}

// New creates a Gateway. Until SetPolicy is called it grants nothing.
func New(opts Options) *Gateway {
	opts = opts.withDefaults()
	g := &Gateway{
		opts:     opts,
		log:      opts.Logger,
		subjects: map[string]*subjectServer{},
		wake:     make(chan struct{}, 1),
	}
	g.policy.Store(policy.Empty())
	return g
}

// SetPolicy replaces the policy snapshot and brings every subject's tool list
// in line with it.
func (g *Gateway) SetPolicy(s *policy.Snapshot) {
	g.policy.Store(s)
	g.policyLoaded.Store(true)
	g.Invalidate()
}

// Invalidate schedules a re-sync of every subject's tool list. Calls coalesce:
// ten invalidations while a sync is running produce one more sync, not ten.
func (g *Gateway) Invalidate() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// Ready reports whether the gateway has read the policy at least once. Before
// that it would serve every agent an empty tool list, which is correct and
// useless, so it does not take traffic.
func (g *Gateway) Ready(*http.Request) error {
	if !g.policyLoaded.Load() {
		return errors.New("policy has not been loaded yet")
	}
	return nil
}

// Start runs the sync loop until ctx ends. It implements manager.Runnable.
func (g *Gateway) Start(ctx context.Context) error {
	sweep := time.NewTicker(time.Minute)
	defer sweep.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-g.wake:
			g.syncAll()
		case <-sweep.C:
			// Also catches catalogs that aged out while nothing else
			// happened.
			g.syncAll()
		}
	}
}

// NeedLeaderElection is false: every replica serves traffic.
func (g *Gateway) NeedLeaderElection() bool { return false }

func (g *Gateway) syncAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	for subject, ss := range g.subjects {
		if g.idle(ss, now) {
			delete(g.subjects, subject)
			continue
		}
		g.syncLocked(subject, ss)
	}
}

func (g *Gateway) idle(ss *subjectServer, now time.Time) bool {
	if now.Sub(ss.lastUsed) < g.opts.IdleServerTTL {
		return false
	}
	if len(ss.streams) > 0 {
		return false
	}
	// A request in flight, a listen stream above all, is a session to the
	// SDK for as long as it lasts.
	for range ss.server.Sessions() {
		return false
	}
	return true
}

// ProtocolVersion is the newest MCP version the gateway speaks to agents, the
// one without sessions.
const ProtocolVersion = "2026-07-28"

// ProtocolVersions are all the versions the gateway speaks to agents, newest
// first: 2026-07-28 and the Streamable HTTP versions before it, which it serves
// without sessions.
var ProtocolVersions = []string{ProtocolVersion, "2025-11-25", "2025-06-18", "2025-03-26"}

// serverFor returns the MCP server of a subject, creating and populating it on
// first use. It is the getServer function of the Streamable HTTP handler.
func (g *Gateway) serverFor(subject string) *mcp.Server {
	g.mu.Lock()
	defer g.mu.Unlock()
	ss, ok := g.subjects[subject]
	if !ok {
		ss = &subjectServer{
			server:  g.newServer(),
			tools:   map[string]exposed{},
			streams: map[chan struct{}]struct{}{},
		}
		ss.server.AddReceivingMiddleware(traceCalls, g.auditRefusals(subject), g.forwardInstructions(subject))
		g.subjects[subject] = ss
		g.syncLocked(subject, ss)
	}
	ss.lastUsed = time.Now()
	return ss.server
}

// auditRefusals records the tools/call requests the SDK refuses by itself, for
// a tool that is not registered on the subject's server. callTool never sees
// those, and an attempt to call a tool outside one's grants is exactly what an
// audit record is for.
func (g *Gateway) auditRefusals(subject string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if call, ok := req.(*mcp.CallToolRequest); ok && call.Params != nil && !g.registered(subject, call.Params.Name) {
				g.log.Info("tool call denied", "subject", subject, "tool", call.Params.Name, "reason", "no grant")
				metrics.RecordDenied(subject)
				span := trace.SpanFromContext(ctx)
				span.SetAttributes(callerAttributes(tokenOf(call), subject)...)
				span.SetAttributes(attribute.String("mcp.outcome", outcomeDenied), attribute.String("error.type", outcomeDenied))
			}
			return next(ctx, method, req)
		}
	}
}

// forwardInstructions puts the backends' instructions into the answer a client
// gets when it starts: server/discover, or initialize in the older versions.
//
// A backend's instructions tell a model how to use its tools — which one to
// reach for first, what an argument means, what a partial answer looks like.
// An agent behind the gateway would otherwise see the tools without any of
// that. They are assembled per request, because they follow the grants: a
// subject sees the instructions of the backends it holds at least one tool
// from, and nothing of the others.
// newServer creates the MCP server one subject is served by — and a preview
// is answered by, so that the two cannot differ.
func (g *Gateway) newServer() *mcp.Server {
	return mcp.NewServer(g.opts.Implementation, &mcp.ServerOptions{
		// No Instructions here: they depend on what the subject may use at
		// the moment it asks, and forwardInstructions writes them into each
		// answer instead.
		//
		// Tools, with change notifications — and nothing else. The SDK
		// advertises logging by default, which the gateway does not relay.
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{ListChanged: true}},
		// Every list this server returns is filtered for one subject. The
		// protocol's default scope is "public", which lets an intermediary
		// serve one subject's tool list to another.
		SetCacheable: func(_ context.Context, _ mcp.Request, c *mcp.Cacheable) {
			c.CacheScope = "private"
		},
		SupportedProtocolVersions: ProtocolVersions,
	})
}

func (g *Gateway) forwardInstructions(subject string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			if err != nil {
				return res, err
			}
			switch r := res.(type) {
			case *mcp.DiscoverResult:
				r.Instructions = g.instructionsFor(subject)
			case *mcp.InitializeResult:
				r.Instructions = g.instructionsFor(subject)
			}
			return res, nil
		}
	}
}

// instructionsFor assembles what a subject is told: the gateway's own
// instructions, if any, then one section per backend it reaches, in server name
// order.
//
// Each section names the backend and the tools the subject has from it — a tool
// renamed by a tool set with the backend's own name beside it. Without that line
// a model reading "use search before get" cannot tell which of its tools the
// sentence is about.
// A backend's text is passed on as it is, including what it says about tools
// the subject was not granted; it is prose, and there is nothing to filter it
// by.
func (g *Gateway) instructionsFor(subject string) string {
	return g.instructionsOf(g.desired(subject))
}

// instructionsOf assembles the instructions for the tools a subject is
// offered: the gateway's own, then each backend's with the tools it gives.
func (g *Gateway) instructionsOf(offered map[string]exposed) string {
	byServer := map[string][]string{}
	for name, w := range offered {
		// A tool offered under a name of its own is listed with the name the
		// backend gives it, which is the name its instructions use.
		listed := name
		if name != w.ref.Tool {
			listed = fmt.Sprintf("%s (%s)", name, w.ref.Tool)
		}
		byServer[w.ref.Server] = append(byServer[w.ref.Server], listed)
	}
	servers := make([]string, 0, len(byServer))
	for server := range byServer {
		servers = append(servers, server)
	}
	sort.Strings(servers)

	var b strings.Builder
	b.WriteString(strings.TrimSpace(g.opts.Instructions))
	for _, server := range servers {
		catalog, ok := g.usableCatalog(server)
		if !ok {
			continue
		}
		text := strings.TrimSpace(catalog.Instructions)
		if text == "" {
			continue
		}
		tools := byServer[server]
		sort.Strings(tools)
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "## %s\n\nTools from this server: %s\n\n%s", server, strings.Join(tools, ", "), text)
	}
	return b.String()
}

func (g *Gateway) registered(subject, name string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	ss, ok := g.subjects[subject]
	if !ok {
		return false
	}
	_, ok = ss.tools[name]
	return ok
}

// desired computes what a subject should currently see.
func (g *Gateway) desired(subject string) map[string]exposed {
	return g.offered(g.policy.Load().Resolve(subject, g.catalogs))
}

// offered is what a resolution comes to on this replica: the tools whose
// catalog is served and still holds them, with the backends' definitions.
func (g *Gateway) offered(res policy.Resolution) map[string]exposed {
	out := make(map[string]exposed, len(res.Tools))
	for name, ref := range res.Tools {
		catalog, ok := g.usableCatalog(ref.Server)
		if !ok {
			continue
		}
		tool, ok := catalog.Tool(ref.Tool)
		if !ok {
			continue
		}
		out[name] = exposed{ref: ref, tool: tool}
	}
	return out
}

// Policy returns the policy snapshot the gateway currently enforces.
func (g *Gateway) Policy() *policy.Snapshot { return g.policy.Load() }

// UsableCatalog returns a backend's catalog while the gateway serves it: it has
// been discovered, and has not been failing for longer than CatalogMaxAge.
func (g *Gateway) UsableCatalog(server string) (*discovery.Catalog, bool) {
	return g.usableCatalog(server)
}

// Instructions returns what the gateway sends a subject as instructions in its
// server/discover answer, as of now.
func (g *Gateway) Instructions(subject string) string { return g.instructionsFor(subject) }

// InstructionsOf returns what an agent offered exactly res is sent as
// instructions, as of now.
func (g *Gateway) InstructionsOf(res policy.Resolution) string { return g.instructionsOf(g.offered(res)) }

// catalogs gives policy resolution the tool names of every usable catalog, so
// that tool set patterns expand against what the gateway would actually serve.
func (g *Gateway) catalogs(server string) ([]string, bool) {
	catalog, ok := g.usableCatalog(server)
	if !ok {
		return nil, false
	}
	return catalog.Names(), true
}

// usableCatalog returns a backend's catalog while it may still be served.
func (g *Gateway) usableCatalog(server string) (*discovery.Catalog, bool) {
	catalog, health, ok := g.opts.Registry.Catalog(server)
	if !ok {
		return nil, false
	}
	if health.Failures > 0 && time.Since(health.LastSuccess) > g.opts.CatalogMaxAge {
		return nil, false
	}
	return catalog, true
}

// syncLocked brings one subject's registered tools in line with desired. Only
// actual differences touch the server, because every AddTool and RemoveTools
// sends the subject's listen streams a list_changed notification — and the
// subject's GET streams are told the same here.
func (g *Gateway) syncLocked(subject string, ss *subjectServer) {
	want := g.desired(subject)
	changed := false
	defer func() {
		if changed {
			for stream := range ss.streams {
				select {
				case stream <- struct{}{}:
				default: // one pending notification says it all
				}
			}
		}
	}()

	var remove []string
	for name := range ss.tools {
		if _, ok := want[name]; !ok {
			remove = append(remove, name)
		}
	}

	for name, w := range want {
		if have, ok := ss.tools[name]; ok && have.tool == w.tool && have.ref == w.ref {
			continue
		}
		// AddTool replaces a tool of the same name, so a changed definition
		// needs no removal first.
		if err := g.register(subject, ss.server, name, w); err != nil {
			g.log.Error(err, "backend tool cannot be exposed", "tool", w.ref.String())
			if _, had := ss.tools[name]; had {
				remove = append(remove, name)
			}
			continue
		}
		ss.tools[name] = w
		changed = true
	}

	if len(remove) > 0 {
		changed = true
		ss.server.RemoveTools(remove...)
		for _, name := range remove {
			delete(ss.tools, name)
		}
	}
}

// register adds one tool to a subject's server.
//
// The definition is the backend's, under the exposed name. The SDK panics on a
// definition it considers malformed — an input schema that is not an object,
// say — and a backend's catalog is not something the gateway gets to vouch
// for, so the panic is turned into an error and the one tool is left out.
func (g *Gateway) register(subject string, server *mcp.Server, name string, w exposed) error {
	return addTool(server, discovery.Exposed(w.tool, name), func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return g.callTool(ctx, subject, req)
	})
}

// addTool adds a tool to a server, turning the SDK's panic over a definition
// it does not accept into an error.
func addTool(server *mcp.Server, tool *mcp.Tool, handler mcp.ToolHandler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the SDK refused the definition: %v", r)
		}
	}()
	server.AddTool(tool, handler)
	return nil
}

// errUnknownTool is what a refused call receives. It is word for word what the
// SDK answers for a tool that is not registered at all, so a caller cannot
// probe for tools it holds no grant on.
func errUnknownTool(name string) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("unknown tool %q", name)}
}

// traceCalls puts every tools/call in a span of its own, a child of the
// caller's when the request carried a traceparent. It runs ahead of
// everything else, so a call the SDK refuses has its span too.
func traceCalls(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		call, ok := req.(*mcp.CallToolRequest)
		if !ok || call.Params == nil {
			return next(ctx, method, req)
		}
		if call.Extra != nil {
			ctx = otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(call.Extra.Header))
		}
		ctx, span := otel.Tracer(tracing.Name).Start(ctx, "tools/call "+call.Params.Name,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				attribute.String("mcp.method.name", "tools/call"),
				attribute.String("gen_ai.operation.name", "execute_tool"),
				attribute.String("gen_ai.tool.name", call.Params.Name),
			))
		defer span.End()
		return next(ctx, method, req)
	}
}

// callTool authorises and forwards one tool call, and records how it went on
// the call's span.
func (g *Gateway) callTool(ctx context.Context, serverSubject string, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	t := &traced{span: trace.SpanFromContext(ctx)}
	res, err := g.forward(ctx, serverSubject, req, t)
	t.span.SetAttributes(attribute.String("mcp.outcome", t.outcome))
	if t.outcome != metrics.CallOK {
		t.span.SetAttributes(attribute.String("error.type", t.outcome))
	}
	// Error marks a failure of the tool or its backend. A call the gateway
	// refused failed nothing: the caller was not allowed.
	switch t.outcome {
	case metrics.CallToolError, metrics.CallBackendError, metrics.CallUnauthorized:
		t.span.SetStatus(codes.Error, t.outcome)
	}
	return res, err
}

// tokenOf is the verified token a request came with, or nil.
func tokenOf(req *mcp.CallToolRequest) *sdkauth.TokenInfo {
	if req.Extra == nil {
		return nil
	}
	return req.Extra.TokenInfo
}

// callerAttributes say on a span who called: user.id, client.id when the
// token names a client, and the attributes taken from its claims. subject
// stands in for user.id when the token has none.
func callerAttributes(info *sdkauth.TokenInfo, subject string) []attribute.KeyValue {
	if info != nil && info.UserID != "" {
		subject = info.UserID
	}
	var attrs []attribute.KeyValue
	if subject != "" {
		attrs = append(attrs, attribute.String("user.id", subject))
	}
	if info == nil {
		return attrs
	}
	if clientID, ok := info.Extra["client_id"].(string); ok {
		attrs = append(attrs, attribute.String("client.id", clientID))
	}
	if claims, ok := info.Extra[auth.SpanAttributesKey].(map[string]string); ok {
		for name, value := range claims {
			attrs = append(attrs, attribute.String(name, value))
		}
	}
	return attrs
}

// outcomeDenied is a call refused by the gateway itself. It is a span's
// outcome only; the metrics count refusals apart, without the tool name.
const outcomeDenied = "denied"

// traced collects what forward learns about a call for its span.
type traced struct {
	span    trace.Span
	outcome string
}

func (t *traced) denied() { t.outcome = outcomeDenied }

// forward authorises and forwards one tool call.
func (g *Gateway) forward(ctx context.Context, serverSubject string, req *mcp.CallToolRequest, t *traced) (*mcp.CallToolResult, error) {
	name := req.Params.Name

	// The subject is taken from the token on this very request, not from the
	// server it arrived at: the server is picked by the same token, and this
	// does not rely on that.
	info := tokenOf(req)
	t.span.SetAttributes(callerAttributes(info, serverSubject)...)
	if info == nil || info.UserID == "" || info.UserID != serverSubject {
		g.log.Info("tool call denied", "subject", serverSubject, "tool", name, "reason", "subject mismatch")
		metrics.RecordDenied(serverSubject)
		t.denied()
		return nil, errUnknownTool(name)
	}
	subject := info.UserID
	audit := g.log.WithValues("subject", subject, "tool", name)
	if clientID, ok := info.Extra["client_id"].(string); ok {
		audit = audit.WithValues("clientID", clientID)
	}

	ref, ok := g.policy.Load().Authorize(subject, name, g.catalogs)
	if !ok {
		audit.Info("tool call denied", "reason", "no grant")
		metrics.RecordDenied(subject)
		t.denied()
		return nil, errUnknownTool(name)
	}
	audit = audit.WithValues("server", ref.Server)
	t.span.SetAttributes(attribute.String("mcp.server", ref.Server), attribute.String("mcp.tool", ref.Tool))
	record := func(outcome string, elapsed time.Duration) {
		t.outcome = outcome
		metrics.RecordToolCall(subject, ref.Server, ref.Tool, outcome, elapsed.Seconds())
	}

	catalog, ok := g.usableCatalog(ref.Server)
	backend, registered := g.opts.Registry.Backend(ref.Server)
	if !ok || !registered {
		audit.Info("tool call failed", "reason", "backend unavailable")
		record(metrics.CallBackendError, 0)
		return unavailableResult(), nil
	}
	if _, exposedNow := catalog.Tool(ref.Tool); !exposedNow {
		audit.Info("tool call denied", "reason", "backend does not expose the tool")
		t.denied()
		return nil, errUnknownTool(name)
	}

	callCtx, cancel := context.WithTimeout(ctx, g.opts.CallTimeout)
	defer cancel()
	if backend.Passthrough() {
		// Only for a backend configured to receive it: the caller's token
		// goes nowhere it was not explicitly meant to go.
		callCtx = credentials.WithCaller(callCtx, req.Extra.Header.Get("Authorization"))
	}
	if token := req.Params.GetProgressToken(); token != nil && req.Session != nil {
		// The agent asked for progress. The backend reports it against a
		// token of the gateway's own, and it goes back to the agent against
		// the agent's.
		callCtx = discovery.WithProgress(callCtx, func(p *mcp.ProgressNotificationParams) {
			_ = req.Session.NotifyProgress(callCtx, &mcp.ProgressNotificationParams{
				ProgressToken: token,
				Progress:      p.Progress,
				Total:         p.Total,
				Message:       p.Message,
			})
		})
	}
	start := time.Now()
	res, err := backend.CallTool(callCtx, &mcp.CallToolParams{
		Name:      ref.Tool,
		Arguments: req.Params.Arguments,
	})
	elapsed := time.Since(start)

	var refused *discovery.RefusedError
	var credential *discovery.CredentialError
	switch {
	case errors.As(err, &refused):
		record(metrics.CallUnauthorized, elapsed)
		if backend.Passthrough() {
			// The caller's own token: a matter between the caller and the
			// backend, and one the caller can act on.
			audit.Info("tool call refused by backend", "status", refused.StatusCode, "duration", elapsed)
			return refusedResult(refused.StatusCode), nil
		}
		audit.Error(err, "tool call refused by backend", "status", refused.StatusCode, "duration", elapsed)
		return unavailableResult(), nil
	case errors.As(err, &credential):
		record(metrics.CallUnauthorized, elapsed)
		audit.Error(err, "tool call failed", "reason", "credentials unavailable", "duration", elapsed)
		return unavailableResult(), nil
	case err != nil:
		record(metrics.CallBackendError, elapsed)
		// A JSON-RPC error from the backend — invalid arguments, typically —
		// is the backend's answer and goes back as it came.
		if wire, ok := discovery.BackendError(err); ok {
			audit.Info("tool call rejected by backend", "code", wire.Code, "duration", elapsed)
			return nil, wire
		}
		audit.Error(err, "tool call failed", "duration", elapsed)
		return unavailableResult(), nil
	case res.IsError:
		record(metrics.CallToolError, elapsed)
		audit.Info("tool call returned an error", "duration", elapsed)
	default:
		record(metrics.CallOK, elapsed)
		audit.Info("tool call", "duration", elapsed)
	}
	return res, nil
}

// refusedResult reports that a Passthrough backend refused the caller's token.
// The status is the one detail passed on: 401 says the token was not accepted,
// 403 that it was and does not reach far enough.
func refusedResult(status int) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(
			"mcp-gateway: the backend serving this tool refused the caller's credentials (HTTP %d %s)", status, http.StatusText(status))}},
	}
}

// unavailableResult reports a backend failure as a tool error, which the model
// on the other end sees and can act on. The cause is logged, not returned: it
// carries backend addresses the caller has no business learning.
func unavailableResult() *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: "mcp-gateway: the backend serving this tool is currently unavailable"}},
	}
}
