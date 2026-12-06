package proxy

import (
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/dialect"
	"github.com/mwpastore/marv/internal/router"
)

// marv has no real creation time for a model. The Anthropic Models API
// documents created_at as possibly "set to an epoch value if the release date
// is unknown", so every model reports the Unix epoch: stable across requests
// and restarts, and recognisably a placeholder.
const (
	modelCreatedUnix    int64 = 0
	modelCreatedRFC3339       = "1970-01-01T00:00:00Z"
)

// maxModelsPageLimit mirrors the Anthropic Models API's upper bound for limit.
const maxModelsPageLimit = 1000

const localOnlySuffix = ":local-only"

// modelObject is one entry of GET /v1/models and the body of
// GET /v1/models/{id}. It is a superset of the OpenAI Model object
// (id, object, created, owned_by) and the Anthropic ModelInfo object
// (id, type, display_name, created_at, lifecycle, capabilities,
// deprecated_at, retires_at, line, max_input_tokens, max_tokens), plus marv's own
// annotations. Both official SDKs ignore fields they do not declare.
type modelObject struct {
	ID string `json:"id"`

	// OpenAI fields.
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`

	// Anthropic fields.
	Type        string `json:"type"`
	DisplayName string `json:"display_name"`
	CreatedAt   string `json:"created_at"`
	Lifecycle   string `json:"lifecycle"`
	// Always present, nullable in the Anthropic ModelInfo schema. marv knows
	// none of capabilities (a different shape from marv_capabilities; a
	// partial object would mislead), deprecated_at, retires_at or line, so
	// they are always null. The token limits come from the catalog entry.
	AnthropicCapabilities any     `json:"capabilities"`
	DeprecatedAt          *string `json:"deprecated_at"`
	RetiresAt             *string `json:"retires_at"`
	Line                  *string `json:"line"`
	MaxInputTokens        *int    `json:"max_input_tokens"`
	MaxTokens             *int    `json:"max_tokens"`

	// marv annotations.
	MarvStatus       catalog.HealthStatus `json:"marv_status"`
	MarvStatusReason string               `json:"marv_status_reason,omitempty"`
	// MarvVariantOf links a variant (an upstream serving-tier variant such as
	// OpenRouter's ":free", or a synthesized ":local-only" entry) back to its
	// base model's canonical ID; absent for non-variant models.
	MarvVariantOf string `json:"marv_variant_of,omitempty"`
	// MarvLocal is true iff requests for this model ID are guaranteed to stay
	// on local: true providers — true for models backed by a local provider and
	// for synthesized ":local-only" variants (including local-capable virtual
	// models, whose base entry has MarvLocal=false because ordinary requests may
	// leave the LAN).
	MarvLocal        bool                 `json:"marv_local"`
	MarvVirtual      bool                 `json:"marv_virtual"`
	MarvCapabilities *config.Capabilities `json:"marv_capabilities,omitempty"`
	// MarvDialects lists the client dialects that can use the model. A chat model
	// serves "openai", "anthropic" and "typesafe" (marv translates between the chat
	// dialects, and a POST /v1/systemone request for a chat model); a TypeSafe model
	// serves "typesafe" alone; a virtual model serves what its targets all can, narrowed
	// by its `dialects`.
	MarvDialects []string `json:"marv_dialects,omitempty"`

	// declaresTypeSafe is set for a virtual model whose `dialects` lists typesafe.
	declaresTypeSafe bool

	// TypeSafe's own model fields, set from the upstream's model list where it has
	// them. They are also what the list's `models` array carries.
	description string
	releaseDate string
}

// typeSafeModel is one entry of the `models` array of GET /v1/models: the TypeSafe API's
// model object.
type typeSafeModel struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	ReleaseDate string `json:"release_date"`
}

// listedForChat reports whether the model belongs in `data`, the list chat clients read:
// it can serve a chat dialect. (A model whose dialects are unknown is kept there.)
func (m modelObject) listedForChat() bool {
	return len(m.MarvDialects) == 0 || slices.Contains(m.MarvDialects, dialect.OpenAI) || slices.Contains(m.MarvDialects, dialect.Anthropic)
}

// listedForTypeSafe reports whether the model belongs in `models`, the list TypeSafe
// clients read: it is meant for POST /v1/systemone, either because it serves nothing
// else or because it is a virtual model that declares typesafe. Every other chat model
// can be named on that endpoint too (the request is translated), but listing them all
// there would bury the models that are for it.
func (m modelObject) listedForTypeSafe() bool {
	return m.declaresTypeSafe || (len(m.MarvDialects) == 1 && m.MarvDialects[0] == config.DialectTypeSafe)
}

func (m modelObject) typeSafeModel() typeSafeModel {
	out := typeSafeModel{Name: m.ID, Description: m.description, ReleaseDate: m.releaseDate}
	if out.ReleaseDate == "" {
		out.ReleaseDate = modelCreatedRFC3339
	}
	return out
}

// modelList is the GET /v1/models envelope. It is three APIs' list shapes at once, so
// no client has to say which it is: the OpenAI shape (object, data), the Anthropic page
// fields (has_more, first_id, last_id), and the TypeSafe shape (models).
//
// `data` holds the models chat clients can use. `models` holds the ones meant for POST
// /v1/systemone (see listedForTypeSafe); a virtual model that declares typesafe next to
// a chat dialect is in both. `models` is not paginated (the TypeSafe API has no
// pagination), so every page carries all of it.
type modelList struct {
	Object  string          `json:"object"`
	Data    []modelObject   `json:"data"`
	HasMore bool            `json:"has_more"`
	FirstID *string         `json:"first_id"`
	LastID  *string         `json:"last_id"`
	Models  []typeSafeModel `json:"models"`
}

// anthropicTokenLimits maps marv capabilities onto Anthropic's
// max_input_tokens and max_tokens. max_input_tokens is MaxInputTokens, or
// ContextWindow when only that is known (input can never exceed the window;
// llama.cpp discovery sets both to n_ctx). max_tokens is MaxOutputTokens.
// Unknown limits are nil, emitted as JSON null.
func anthropicTokenLimits(c *config.Capabilities) (maxInput, maxOutput *int) {
	if c == nil {
		return nil, nil
	}
	maxInput = c.MaxInputTokens
	if maxInput == nil {
		maxInput = c.ContextWindow
	}
	return maxInput, c.MaxOutputTokens
}

func newModelObject(e *catalog.ModelEntry, snap *router.Snapshot) modelObject {
	maxInput, maxOutput := anthropicTokenLimits(e.Capabilities)
	return modelObject{
		MarvDialects:     snap.ModelDialects(e.ID),
		declaresTypeSafe: e.Virtual && snap.VirtualModelDeclaresDialect(e.ID, config.DialectTypeSafe),
		description:      e.Description,
		releaseDate:      e.ReleaseDate,
		ID:               e.ID,
		Object:           "model",
		Created:          modelCreatedUnix,
		OwnedBy:          e.Provider,
		Type:             "model",
		DisplayName:      e.ID,
		CreatedAt:        modelCreatedRFC3339,
		Lifecycle:        "active",
		MaxInputTokens:   maxInput,
		MaxTokens:        maxOutput,
		MarvStatus:       e.Status,
		MarvStatusReason: e.StatusReason,
		MarvVariantOf:    e.VariantOf,
		MarvLocal:        e.Local,
		MarvVirtual:      e.Virtual,
		MarvCapabilities: e.Capabilities,
	}
}

func modelObjectForKey(e *catalog.ModelEntry, auth *router.AuthResult) modelObject {
	obj := newModelObject(e, auth.Snapshot())
	// Never hand a key a link to a base model it may not itself see (or to a
	// suppressed literal `:local-only` catalog entry): the variant annotation
	// must not reveal IDs absent from this key's own listing.
	if obj.MarvVariantOf != "" && (!auth.AllowsModel(obj.MarvVariantOf) || strings.HasSuffix(obj.MarvVariantOf, localOnlySuffix)) {
		obj.MarvVariantOf = ""
	}
	return obj
}

func newLocalOnlyModelObject(e *catalog.ModelEntry, snap *router.Snapshot) modelObject {
	obj := newModelObject(e, snap)
	obj.ID = e.ID + localOnlySuffix
	obj.DisplayName = obj.ID
	obj.MarvVariantOf = e.ID
	obj.MarvLocal = true
	return obj
}

// entryVisible reports whether catalog entry e is listed for auth: exposed,
// on the key's allow-list, and (when healthyOnly) healthy. Literal
// `:local-only` entries are never listed: `:local-only` is a reserved
// downstream modifier stripped unconditionally by
// config.ParseRequestedModel before catalog lookup, so such an entry is
// unreachable through the normal request path and advertising it would make
// the listing and router disagree. Shared by the list and single-model paths
// so the two cannot drift; exposure is re-checked here (harmlessly redundant
// for ListExposed) so the predicate is self-contained for catalog.Get too.
func entryVisible(e *catalog.ModelEntry, auth *router.AuthResult, healthyOnly bool) bool {
	if strings.HasSuffix(e.ID, localOnlySuffix) {
		return false
	}
	if !e.Exposed || !auth.AllowsModel(e.ID) {
		return false
	}
	return !healthyOnly || e.Status == catalog.StatusHealthy
}

// isLocalOnlyEligible reports whether an exposed catalog entry can serve
// `:local-only` requests: any local real model, or any virtual model that still
// has a statically reachable local candidate after `:local-only` pruning.
// Entries whose ID already ends in `:local-only` are never re-suffixed, and a
// nil snapshot fails closed for virtual models.
func isLocalOnlyEligible(e *catalog.ModelEntry, snap *router.Snapshot) bool {
	if strings.HasSuffix(e.ID, localOnlySuffix) {
		return false
	}
	if e.Virtual {
		return snap != nil && snap.VirtualModelLocalCapable(e.ID)
	}
	return e.Local
}

// visibleModels returns the exposed catalog entries the key may see — plus
// synthesized `:local-only` variants for local real models and local-capable
// virtual models — sorted by ID.
func (s *Server) visibleModels(auth *router.AuthResult, healthyOnly bool) []modelObject {
	entries := s.catalog.ListExposed()
	snap := auth.Snapshot()
	data := make([]modelObject, 0, len(entries))
	for _, e := range entries {
		if !entryVisible(e, auth, healthyOnly) {
			continue
		}
		data = append(data, modelObjectForKey(e, auth))

		if isLocalOnlyEligible(e, snap) {
			data = append(data, newLocalOnlyModelObject(e, snap))
		}
	}

	// Re-sort so paginateModels's binary search stays exact: ':' (0x3A) sorts
	// after '-' (0x2D) and '/', so "<id>:local-only" can sort after sibling IDs
	// such as "<id>-2".
	sort.Slice(data, func(i, j int) bool { return data[i].ID < data[j].ID })
	return data
}

// visibleModel resolves a single model ID for GET /v1/models/{id} without
// rebuilding the full listing, applying the exact same exposure, allow-list,
// literal-modifier suppression, and local-only eligibility rules as visibleModels.
func (s *Server) visibleModel(auth *router.AuthResult, id string) (modelObject, bool) {
	if baseID, ok := strings.CutSuffix(id, localOnlySuffix); ok {
		e, found := s.catalog.Get(baseID)
		if !found || !entryVisible(e, auth, false) || !isLocalOnlyEligible(e, auth.Snapshot()) {
			return modelObject{}, false
		}
		return newLocalOnlyModelObject(e, auth.Snapshot()), true
	}
	e, found := s.catalog.Get(id)
	if !found || !entryVisible(e, auth, false) {
		return modelObject{}, false
	}
	return modelObjectForKey(e, auth), true
}

func (s *Server) handleListModels(w http.ResponseWriter, r *http.Request) {
	secret := extractAPIKey(r)
	auth, err := s.router.AuthenticateWithSnapshot(secret)
	if err != nil {
		writeJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}

	q := r.URL.Query()
	afterID, beforeID := q.Get("after_id"), q.Get("before_id")
	if afterID != "" && beforeID != "" {
		writeJSONError(w, http.StatusBadRequest, "after_id and before_id are mutually exclusive")
		return
	}
	limit := 0 // no limit: return the whole list as one page
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxModelsPageLimit {
			writeJSONError(w, http.StatusBadRequest, "limit must be an integer between 1 and "+strconv.Itoa(maxModelsPageLimit))
			return
		}
		limit = n
	}

	// Exposure, the key's allow-list and healthy_only are applied before
	// pagination, so cursors only ever walk the list this key may see.
	all := s.visibleModels(auth, q.Get("healthy_only") == "true")
	data := make([]modelObject, 0, len(all))
	typeSafe := []typeSafeModel{}
	for _, m := range all {
		if m.listedForTypeSafe() {
			typeSafe = append(typeSafe, m.typeSafeModel())
		}
		if m.listedForChat() {
			data = append(data, m)
		}
	}
	page, hasMore := paginateModels(data, afterID, beforeID, limit)

	out := modelList{Object: "list", Data: page, HasMore: hasMore, Models: typeSafe}
	if len(page) > 0 {
		first, last := page[0].ID, page[len(page)-1].ID
		out.FirstID, out.LastID = &first, &last
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// paginateModels slices data (sorted by ID) with Anthropic-style cursors.
// Cursors are compared by ID rather than looked up, so a cursor that is not
// (or is no longer) in the list still resumes at the position it would have
// occupied. has_more reports whether more items exist in the paging
// direction: after the page for after_id or no cursor, before it for
// before_id. limit <= 0 means no limit.
func paginateModels(data []modelObject, afterID, beforeID string, limit int) ([]modelObject, bool) {
	start, end := 0, len(data)
	switch {
	case beforeID != "":
		end = sort.Search(len(data), func(i int) bool { return data[i].ID >= beforeID })
		if limit > 0 && end-limit > 0 {
			start = end - limit
		}
		return data[start:end], start > 0
	case afterID != "":
		start = sort.Search(len(data), func(i int) bool { return data[i].ID > afterID })
	}
	if limit > 0 && start+limit < end {
		end = start + limit
	}
	return data[start:end], end < len(data)
}

// handleGetModel serves GET /v1/models/{id...}. The wildcard captures the
// rest of the path, so IDs containing '/' work whether the client sends them
// raw or percent-encoded. An ID that is not exposed or not allowed for the key
// gets the same 404, so the endpoint reveals nothing the list does not.
func (s *Server) handleGetModel(w http.ResponseWriter, r *http.Request) {
	secret := extractAPIKey(r)
	auth, err := s.router.AuthenticateWithSnapshot(secret)
	if err != nil {
		writeJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}

	id := r.PathValue("id")
	if m, ok := s.visibleModel(auth, id); ok {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(m)
		return
	}
	writeJSONError(w, http.StatusNotFound, "model not found")
}
