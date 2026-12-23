// Copyright (C) 2026 Wepala, LLC
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package application

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/pkg/utils"
)

// PresetResourceType defines a single resource type within a preset.
type PresetResourceType struct {
	Name        string
	Slug        string
	Description string
	Context     json.RawMessage
	Schema      json.RawMessage
	Fixtures    []json.RawMessage // optional seed data created on install
	// AccountScope says who owns the type's records, and who reads them once
	// the read fence is armed. Empty, the default, is an account: every record
	// names the account it was written for, and inside the account the
	// instance's ACCOUNT_VISIBILITY decides who reads it.
	// AccountScopeInstance declares the type instance-scoped: its records are
	// the instance's own configuration and belong to no person, so outside
	// ACCOUNT_MODE=off they are stored under InstanceAccountID whoever writes
	// them, a write of one with no account is never refused, every account
	// reads them, and only the instance's admin changes them.
	// AccountScopeMember declares the type member-private: inside the account
	// fence only the record's creator, or a member holding a read grant, reads
	// it, whatever ACCOUNT_VISIBILITY says. The account's owners and admins are
	// no exception: they neither read it nor manage the permissions on it,
	// though they still change and delete it. AccountScopeAccount declares it
	// account-shared: every member and agent of the account reads it.
	AccountScope string
}

// PresetSidebarConfig holds default sidebar settings applied when a preset is installed.
type PresetSidebarConfig struct {
	HiddenSlugs []string          // resource type slugs hidden by default
	MenuGroups  map[string]string // slug -> parent slug for sidebar nesting
}

// PresetHTTPHandler describes one HTTP route contributed by a preset. The
// Factory is invoked once at server start with the same BehaviorServices that
// behavior factories receive, so handlers can close over real repositories
// without depending on Fx directly.
//
// Path is relative to /api: a preset declaring Path "/leads/upload" mounts at
// /api/leads/upload. Protected selects the auth-gated group; public handlers
// land on the bare /api group and run without auth middleware.
type PresetHTTPHandler struct {
	Method    string // GET, POST, PUT, PATCH, DELETE, OPTIONS, HEAD
	Path      string // relative to /api, e.g. "/leads/upload"
	Factory   func(BehaviorServices) http.HandlerFunc
	Protected bool // true => mount behind auth middleware
}

// PresetDefinition defines a named preset package that bundles resource types,
// behaviors, screen components, sidebar configuration, and HTTP routes.
type PresetDefinition struct {
	Name         string
	Description  string
	Types        []PresetResourceType
	Behaviors    map[string]BehaviorFactory       // slug -> factory invoked at startup with services
	BehaviorMeta map[string]entities.BehaviorMeta // slug -> metadata for UI/config
	// Features declares the feature flags this preset owns, keyed by flag key.
	// Unlike Behaviors, whose slug IS a resource type slug, a feature key is
	// its own namespace and need not correspond to any type — a preset may
	// gate a capability that spans several types, or none. Declarations are
	// read straight from this registry at resolution time rather than copied
	// anywhere, so installing a preset makes its features known immediately
	// and nothing has to be persisted or replayed. See FeatureRegistry.
	Features map[string]entities.FeatureMeta
	Screens  fs.FS                // optional embedded screen components
	Sidebar  *PresetSidebarConfig // optional sidebar defaults
	Handlers []PresetHTTPHandler  // optional HTTP routes mounted under /api
	// Links declares cross-type relationships that live outside any resource
	// type's schema. Each link activates when both SourceType and TargetType
	// are installed — enabling a "finance-education" integration preset to
	// link Invoice and Guardian without either preset depending on the other.
	// See PresetLinkDefinition for semantics.
	Links       []PresetLinkDefinition
	AutoInstall bool // if true, types are auto-created at startup
	// Consolidates lists resource type slugs whose resources carry
	// unstructured episodic content (notes, transcripts, captured web pages,
	// free-text observations) that memory consolidation should distill facts
	// from. Structured domain types are already semantic memory — their typed
	// data and graph projection state the knowledge directly — so running LLM
	// fact-extraction over them would only duplicate it at BYOK cost; leave
	// them undeclared. Nothing is eligible by default, and a preset may
	// declare slugs a companion preset defines. Memory types themselves
	// (fact, playbook) are never eligible regardless of declarations.
	Consolidates []string
}

// InstallPresetResult reports which types were created, updated, unchanged, or
// skipped. Unchanged differs from Skipped: Unchanged means update=true and the
// preset matches what's stored (no event emitted), while Skipped means
// update=false and the caller asked to leave existing types alone.
type InstallPresetResult struct {
	Created   []string       `json:"created"`
	Updated   []string       `json:"updated,omitempty"`
	Unchanged []string       `json:"unchanged,omitempty"`
	Skipped   []string       `json:"skipped"`
	Seeded    map[string]int `json:"seeded,omitempty"` // slug -> count of fixtures created
	Warnings  []string       `json:"warnings,omitempty"`
}

// ReconcilePresetResult reports the outcome of an additive schema and
// `@context` reconcile (issues #379 and #510) across one preset's types. Types the preset declares but that
// aren't installed are absent entirely; creating them is InstallPreset's job,
// not this one's.
//
// The categories are reported separately rather than folded together because
// they demand different responses — a reconcile that quietly does nothing is
// the failure mode this whole change exists to end:
//
//   - Failed and NoSchema mean writes to at least one property ARE still being
//     dropped. Both are urgent.
//   - Refused and RefusedContext mean a definition is being held at its stored
//     form. Reads and writes still resolve through it, so nothing is being
//     lost; what needs an operator is the divergence itself. For a context term
//     that would have REPOINTED a predicate, holding is what prevents the loss
//     — adopting it would orphan every edge already written (issue #513).
type ReconcilePresetResult struct {
	// Updated lists types whose stored schema, `@context`, or both were
	// rewritten AND which then passed confirmWritesLand: every added property
	// has its projection column, and every reference property has a `@context`
	// term its predicate resolves back through. A type failing either check is
	// reported under Failed instead — a column that cannot be written to and a
	// reference that cannot be read back are the same silent drop, and neither
	// is a completed reconcile.
	Updated []string `json:"updated,omitempty"`
	// Unchanged lists types already in sync — the steady-state boot. A type
	// whose ONLY delta was held back appears here too, alongside its entry in
	// Refused or RefusedContext: nothing was written, but something still needs
	// an operator. Note this branch is not a free pass — a type whose
	// references have no covering term is reported Failed from here as well,
	// every boot, because that condition is permanent (issue #513).
	Unchanged []string `json:"unchanged,omitempty"`
	// Refused maps a slug to the properties whose definitions diverged
	// non-additively and were therefore HELD at their stored definition. The
	// type's genuinely additive properties were still merged (refusal is
	// per-property, not per-type), so a slug can appear here and in Updated at
	// the same time. Held properties need an operator decision.
	Refused map[string][]string `json:"refused,omitempty"`
	// RefusedContext maps a slug to the `@context` terms whose definitions
	// diverged from the preset's and were therefore HELD at their stored
	// definition (issue #510). Reported apart from Refused because the two
	// need different operator fixes: a held schema property is a shape
	// disagreement about a column, while a held context term is a
	// disagreement about which predicate a reference is keyed by — and
	// repointing that one orphans edges already written under the stored IRI.
	// As with Refused, holding is per-term and the type's additive terms
	// still landed, so a slug can appear here and in Updated at once.
	RefusedContext map[string][]string `json:"refusedContext,omitempty"`
	// Repointed maps a slug to the terms held because ADOPTING them would move
	// a predicate that already has data (issue #513). Separate from
	// RefusedContext because the cause and the fix both differ: nothing
	// diverged, the stored context simply never had the term, and the way
	// forward is `resource-type adopt-term`, which records the old IRI so
	// existing edges keep resolving.
	Repointed map[string][]string `json:"repointed,omitempty"`
	// ClassMovers names, per slug, held terms that are not `@type` but move
	// the type's class through it — a prefix the stored `@type` expands
	// through. A sweep skips them exactly as it skips `@type`, so the remedy
	// must name each one (issue #521).
	ClassMovers map[string][]string `json:"classMovers,omitempty"`
	// UnparseableContext maps a slug to why its stored `@context` could not be
	// read. Its schema is still merged; only the context half is skipped.
	UnparseableContext map[string]string `json:"unparseableContext,omitempty"`
	// Failed maps a slug to why writes to it may still be dropped. Three
	// causes, which differ in kind: the update errored; it succeeded while the
	// projection column did not actually appear; or the type declares a
	// reference property with no explicit `@context` entry — a packaging gap an
	// additive merge cannot close, reported on every boot for as long as it
	// lasts.
	Failed map[string]string `json:"failed,omitempty"`
	// NoSchema lists preset types that declare no JSON Schema at all. Their
	// projection tables carry only base columns, so every data field is dropped
	// on write — usually a preset packaging mistake, and never a healthy no-op.
	NoSchema []string `json:"noSchema,omitempty"`
}

// presetMatchesResourceType reports whether the preset's definition matches
// the stored type. Slug is equal by construction (the lookup key); Status is
// carried over on update and so is deliberately not compared.
func presetMatchesResourceType(existing *entities.ResourceType, pt PresetResourceType) bool {
	if existing.Name() != pt.Name {
		return false
	}
	if existing.Description() != pt.Description {
		return false
	}
	if !jsonEquivalent(existing.Context(), pt.Context) {
		return false
	}
	return jsonEquivalent(existing.Schema(), pt.Schema)
}

// jsonEquivalent reports whether two json.RawMessage blobs decode to the same
// JSON value, tolerating whitespace and key-order differences. Malformed JSON
// on either side returns false so the caller routes to the non-match (update)
// path, where downstream validation can reject the bad blob instead of it
// being silently treated as equivalent to stored data.
func jsonEquivalent(a, b json.RawMessage) bool {
	aEmpty := len(a) == 0
	bEmpty := len(b) == 0
	if aEmpty && bEmpty {
		return true
	}
	if aEmpty != bEmpty {
		return false
	}
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

// PresetRegistry holds all registered presets. Preset packages call Add() to register.
type PresetRegistry struct {
	mu      sync.RWMutex
	presets map[string]PresetDefinition
}

// NewPresetRegistry creates an empty registry.
func NewPresetRegistry() *PresetRegistry {
	return &PresetRegistry{
		presets: make(map[string]PresetDefinition),
	}
}

// Add registers a preset. Returns an error if the definition is invalid.
// If a preset with the same name already exists, it is replaced.
func (r *PresetRegistry) Add(def PresetDefinition) error {
	if def.Name == "" {
		return fmt.Errorf("preset name must not be empty")
	}
	for i, pt := range def.Types {
		if pt.Name == "" || pt.Slug == "" {
			return fmt.Errorf("type at index %d in preset %q: name and slug are required", i, def.Name)
		}
		if err := pt.validateFixtures(); err != nil {
			return fmt.Errorf("preset %q: %w", def.Name, err)
		}
	}
	for slug, factory := range def.Behaviors {
		if factory == nil {
			return fmt.Errorf("preset %q: behavior factory for slug %q is nil", def.Name, slug)
		}
	}
	if err := validatePresetFeatures(def); err != nil {
		return err
	}
	if err := validateHandlers(def); err != nil {
		return err
	}
	if err := validatePresetLinks(def); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.presets[def.Name] = def
	return nil
}

// validatePresetFeatures holds preset declarations to the same standard as
// code declarations. Without it FeatureRegistry's contract — that an invalid
// declaration fails the boot rather than being resolved against — would only
// hold for code, and a preset could ship a key nothing can gate.
//
// The map key and the declaration's own Key must agree. If they diverge —
// Features: {"a": {Key: "b"}} — Lookup("a") finds the declaration while
// resolution folds the value under "b", so Enabled("a") never finds its key in
// the resolved set and falls through to the declared default, ignoring every
// stored override permanently.
func validatePresetFeatures(def PresetDefinition) error {
	for key, meta := range def.Features {
		if key != meta.Key {
			return fmt.Errorf(
				"preset %q: feature declared under key %q but names itself %q; "+
					"resolution would fold its value under a key nothing looks up",
				def.Name, key, meta.Key)
		}
		if err := meta.Validate(); err != nil {
			return fmt.Errorf("preset %q: %w", def.Name, err)
		}
	}
	return nil
}

// validatePresetLinks enforces per-preset invariants on Links: each entry
// must declare SourceType, TargetType, and PropertyName, and no two entries
// within the same preset may share (SourceType, CamelToSnake(PropertyName))
// since that's the actual DB column uniqueness key. validateLinkDefinition
// already rejects underscores so raw PropertyName collisions and snake_case
// column collisions can't diverge, but keying on the snake_case form here
// keeps the dedup aligned with the DDL invariant even if that upstream rule
// changes.
func validatePresetLinks(def PresetDefinition) error {
	if len(def.Links) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(def.Links))
	for i, l := range def.Links {
		if err := validateLinkDefinition(l); err != nil {
			return fmt.Errorf("preset %q: links[%d]: %w", def.Name, i, err)
		}
		key := l.SourceType + "|" + utils.CamelToSnake(l.PropertyName)
		if _, dup := seen[key]; dup {
			return fmt.Errorf(
				"preset %q: links[%d] duplicates (source=%q, property=%q) within the preset",
				def.Name, i, l.SourceType, l.PropertyName,
			)
		}
		seen[key] = struct{}{}
	}
	return nil
}

// MustAdd registers a preset and panics if the definition is invalid.
// Use for init-time registration of known-good preset data.
func (r *PresetRegistry) MustAdd(def PresetDefinition) {
	if err := r.Add(def); err != nil {
		panic(fmt.Sprintf("preset registration failed: %v", err))
	}
}

// Get returns a preset by name. The returned value is a deep copy safe to mutate.
func (r *PresetRegistry) Get(name string) (PresetDefinition, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	def, ok := r.presets[name]
	return def.clone(), ok
}

// List returns all registered presets sorted by name. Returned values are deep copies.
func (r *PresetRegistry) List() []PresetDefinition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]PresetDefinition, 0, len(r.presets))
	for _, def := range r.presets {
		result = append(result, def.clone())
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	return result
}

// WithAccountScope returns t declaring scope as its AccountScope.
func (t PresetResourceType) WithAccountScope(scope string) PresetResourceType {
	t.AccountScope = scope
	return t
}

// AccountScopes returns the AccountScope each registered preset declares for
// a type, by slug, for the types that declare one.
func (r *PresetRegistry) AccountScopes() map[string]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	scopes := make(map[string]string)
	for _, def := range r.presets {
		for _, t := range def.Types {
			if t.AccountScope != "" {
				scopes[t.Slug] = t.AccountScope
			}
		}
	}
	return scopes
}

// InstanceScopedTypes returns the slugs of the resource types the registered
// presets declare instance-scoped (PresetResourceType.AccountScope).
func (r *PresetRegistry) InstanceScopedTypes() map[string]bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	scoped := make(map[string]bool)
	for _, def := range r.presets {
		for _, t := range def.Types {
			if t.AccountScope == AccountScopeInstance {
				scoped[t.Slug] = true
			}
		}
	}
	return scoped
}

// ConsolidationEligible returns the union of resource type slugs the
// registered presets declare consolidation-eligible (PresetDefinition.
// Consolidates). Memory type slugs are stripped as a hard invariant — a
// preset that (incorrectly) declares fact or playbook never loops the
// consolidation subscriber onto its own output. An empty set means
// consolidation has nothing to process, which is the correct default.
func (r *PresetRegistry) ConsolidationEligible() map[string]bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	eligible := make(map[string]bool)
	for _, def := range r.presets {
		for _, slug := range def.Consolidates {
			if slug == "" || memoryTypeSlugs[slug] {
				continue
			}
			eligible[slug] = true
		}
	}
	return eligible
}

// clone returns a deep copy of the definition, so callers cannot mutate registry internals.
func (d PresetDefinition) clone() PresetDefinition {
	if d.Types != nil {
		types := make([]PresetResourceType, len(d.Types))
		for i, t := range d.Types {
			types[i] = t
			if t.Context != nil {
				types[i].Context = append(json.RawMessage(nil), t.Context...)
			}
			if t.Schema != nil {
				types[i].Schema = append(json.RawMessage(nil), t.Schema...)
			}
			if t.Fixtures != nil {
				fixtures := make([]json.RawMessage, len(t.Fixtures))
				for j, f := range t.Fixtures {
					fixtures[j] = append(json.RawMessage(nil), f...)
				}
				types[i].Fixtures = fixtures
			}
		}
		d.Types = types
	}
	if d.Behaviors != nil {
		behaviors := make(map[string]BehaviorFactory, len(d.Behaviors))
		for k, v := range d.Behaviors {
			behaviors[k] = v
		}
		d.Behaviors = behaviors
	}
	if d.BehaviorMeta != nil {
		meta := make(map[string]entities.BehaviorMeta, len(d.BehaviorMeta))
		for k, v := range d.BehaviorMeta {
			meta[k] = v
		}
		d.BehaviorMeta = meta
	}
	if d.Features != nil {
		features := make(map[string]entities.FeatureMeta, len(d.Features))
		for k, v := range d.Features {
			features[k] = v
		}
		d.Features = features
	}
	if d.Handlers != nil {
		handlers := make([]PresetHTTPHandler, len(d.Handlers))
		copy(handlers, d.Handlers)
		d.Handlers = handlers
	}
	if d.Links != nil {
		links := make([]PresetLinkDefinition, len(d.Links))
		copy(links, d.Links)
		d.Links = links
	}
	if d.Consolidates != nil {
		consolidates := make([]string, len(d.Consolidates))
		copy(consolidates, d.Consolidates)
		d.Consolidates = consolidates
	}
	if d.Sidebar != nil {
		s := *d.Sidebar
		if s.HiddenSlugs != nil {
			hs := make([]string, len(s.HiddenSlugs))
			copy(hs, s.HiddenSlugs)
			s.HiddenSlugs = hs
		}
		if s.MenuGroups != nil {
			mg := make(map[string]string, len(s.MenuGroups))
			for k, v := range s.MenuGroups {
				mg[k] = v
			}
			s.MenuGroups = mg
		}
		d.Sidebar = &s
	}
	return d
}

// ScreenManifest walks the Screens FS and returns a map of typeSlug to screen
// filenames. Returns nil if Screens is nil or contains no .mjs files.
// Only files at exactly one level of nesting (<typeSlug>/<ScreenName>.mjs) are
// included; deeper paths are ignored.
func (d PresetDefinition) ScreenManifest() map[string][]string {
	if d.Screens == nil {
		return nil
	}
	manifest := make(map[string][]string)
	// WalkDir error is intentionally not propagated: the Screens FS is an
	// embedded filesystem whose contents are guaranteed at compile time.
	// If WalkDir fails (e.g., root unreadable), manifest stays empty and
	// the method returns nil — the same result as "no screens".
	_ = fs.WalkDir(d.Screens, ".", func(p string, entry fs.DirEntry, err error) error { //nolint:errcheck
		if err != nil || entry.IsDir() {
			return nil //nolint:nilerr // skip unreadable entries
		}
		if !strings.HasSuffix(p, ".mjs") {
			return nil
		}
		dir := path.Dir(p)
		if dir == "." {
			return nil // files must be under a type-slug directory
		}
		if strings.Contains(dir, "/") {
			return nil // ignore nested paths; only <typeSlug>/<ScreenName>.mjs is supported
		}
		manifest[dir] = append(manifest[dir], path.Base(p))
		return nil
	})
	if len(manifest) == 0 {
		return nil
	}
	for slug := range manifest {
		sort.Strings(manifest[slug])
	}
	return manifest
}

// Behaviors returns a merged ResourceBehaviorRegistry from all registered presets,
// invoking each preset's BehaviorFactory exactly once with the supplied services.
// Presets are processed in alphabetical order; if multiple presets declare a behavior
// for the same slug, the last preset alphabetically wins and a warning is logged
// (when services.Logger is non-nil). Returns an error if any factory is nil or
// returns a nil ResourceBehavior — Add() rejects nil factories at registration time,
// so the nil-factory branch here is defense in depth.
func (r *PresetRegistry) Behaviors(services BehaviorServices) (ResourceBehaviorRegistry, error) {
	// Snapshot presets under the lock so we don't hold it while invoking
	// factories or the logger (either of which could be slow or call back
	// into the registry).
	r.mu.RLock()
	names := make([]string, 0, len(r.presets))
	snapshot := make(map[string]map[string]BehaviorFactory, len(r.presets))
	for name, def := range r.presets {
		names = append(names, name)
		if len(def.Behaviors) == 0 {
			continue
		}
		factories := make(map[string]BehaviorFactory, len(def.Behaviors))
		for slug, f := range def.Behaviors {
			factories[slug] = f
		}
		snapshot[name] = factories
	}
	r.mu.RUnlock()

	sort.Strings(names)

	behaviors := make(ResourceBehaviorRegistry)
	source := make(map[string]string) // slug -> preset name that registered it
	for _, name := range names {
		for slug, factory := range snapshot[name] {
			if factory == nil {
				return nil, fmt.Errorf("preset %q: behavior factory for slug %q is nil", name, slug)
			}
			if prev, ok := source[slug]; ok && !isNilInterface(services.Logger) {
				services.Logger.Warn(context.Background(),
					"resource behavior overridden by later preset",
					"slug", slug, "previousPreset", prev, "newPreset", name)
			}
			behavior := factory(services)
			if behavior == nil {
				return nil, fmt.Errorf("preset %q: behavior factory for slug %q returned nil", name, slug)
			}
			behaviors[slug] = behavior
			source[slug] = name
		}
	}
	return behaviors, nil
}

// MountedHandler is a fully-resolved preset HTTP route, ready to mount on the
// HTTP router. Source names the preset that contributed it, surfaced in
// collision errors and startup logs.
type MountedHandler struct {
	Method    string
	Path      string
	Protected bool
	Handler   http.HandlerFunc
	Source    string
}

// validHTTPMethods is the allowlist for PresetHTTPHandler.Method. Uppercase
// only — matches the constants in net/http. CONNECT and TRACE are omitted by
// design: preset endpoints have no legitimate use for them.
var validHTTPMethods = map[string]struct{}{
	http.MethodGet:     {},
	http.MethodPost:    {},
	http.MethodPut:     {},
	http.MethodPatch:   {},
	http.MethodDelete:  {},
	http.MethodOptions: {},
	http.MethodHead:    {},
}

// validateHandlers enforces the per-preset invariants on PresetDefinition.Handlers:
// non-empty path, known HTTP verb, non-nil factory, and no intra-preset duplicates
// of "METHOD /path". Cross-preset collisions are detected later in Handlers().
func validateHandlers(def PresetDefinition) error {
	if len(def.Handlers) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(def.Handlers))
	for i, h := range def.Handlers {
		if h.Path == "" {
			return fmt.Errorf("preset %q: handler[%d] path is empty", def.Name, i)
		}
		// A path without a leading slash silently produces a wrong route once
		// concatenated with the /api group prefix (e.g. "leads" -> "/apileads").
		if !strings.HasPrefix(h.Path, "/") {
			return fmt.Errorf("preset %q: handler[%d] path %q must start with %q",
				def.Name, i, h.Path, "/")
		}
		// Handler paths are documented as relative to the /api router group,
		// so an already-prefixed "/api/leads" would mount at "/api/api/leads".
		// Reject such paths so the runtime matches the documented contract.
		if h.Path == "/api" || strings.HasPrefix(h.Path, "/api/") {
			return fmt.Errorf("preset %q: handler[%d] path %q must be relative to %q, not include it",
				def.Name, i, h.Path, "/api")
		}
		if _, ok := validHTTPMethods[h.Method]; !ok {
			return fmt.Errorf("preset %q: handler[%d] method %q is not a known HTTP verb", def.Name, i, h.Method)
		}
		if h.Factory == nil {
			return fmt.Errorf("preset %q: handler[%d] factory is nil", def.Name, i)
		}
		key := h.Method + " " + h.Path
		if _, dup := seen[key]; dup {
			return fmt.Errorf("preset %q: handler[%d] duplicates %q within the same preset", def.Name, i, key)
		}
		seen[key] = struct{}{}
	}
	return nil
}

// Handlers returns all preset-contributed HTTP routes, with each Factory
// invoked once with the supplied services. Ordering is alphabetical by preset
// name, preserving each preset's declared handler order. Returns an error if
// any factory is nil or returns nil, or if two presets declare the same
// "METHOD /path" — startup fails so the conflict can't go unnoticed.
func (r *PresetRegistry) Handlers(services BehaviorServices) ([]MountedHandler, error) {
	r.mu.RLock()
	names := make([]string, 0, len(r.presets))
	snapshot := make(map[string][]PresetHTTPHandler, len(r.presets))
	for name, def := range r.presets {
		names = append(names, name)
		if len(def.Handlers) == 0 {
			continue
		}
		copied := make([]PresetHTTPHandler, len(def.Handlers))
		copy(copied, def.Handlers)
		snapshot[name] = copied
	}
	r.mu.RUnlock()

	sort.Strings(names)

	var mounted []MountedHandler
	source := make(map[string]string) // "METHOD /path" -> preset name
	for _, name := range names {
		for i, h := range snapshot[name] {
			if h.Factory == nil {
				return nil, fmt.Errorf("preset %q: handler[%d] factory is nil", name, i)
			}
			key := h.Method + " " + h.Path
			if prev, ok := source[key]; ok {
				return nil, fmt.Errorf("preset %q and preset %q both declare handler %q",
					prev, name, key)
			}
			fn := h.Factory(services)
			if fn == nil {
				return nil, fmt.Errorf("preset %q: handler[%d] factory returned nil", name, i)
			}
			source[key] = name
			mounted = append(mounted, MountedHandler{
				Method:    h.Method,
				Path:      h.Path,
				Protected: h.Protected,
				Handler:   fn,
				Source:    name,
			})
		}
	}
	return mounted, nil
}

// validateFixtures checks that fixture data is well-formed at registration time.
func (pt PresetResourceType) validateFixtures() error {
	if len(pt.Fixtures) == 0 {
		return nil
	}
	if len(pt.Schema) == 0 {
		return fmt.Errorf("type %q has fixtures but no schema", pt.Slug)
	}
	for i, f := range pt.Fixtures {
		if !json.Valid(f) {
			return fmt.Errorf("type %q fixture[%d] is not valid JSON", pt.Slug, i)
		}
		var obj map[string]any
		if err := json.Unmarshal(f, &obj); err != nil || obj == nil {
			return fmt.Errorf("type %q fixture[%d] must be a JSON object", pt.Slug, i)
		}
	}
	return nil
}

// BehaviorsMeta returns a merged BehaviorMetaRegistry from all registered presets.
// Same merge semantics as Behaviors(): alphabetical order, last wins.
func (r *PresetRegistry) BehaviorsMeta() BehaviorMetaRegistry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.presets))
	for name := range r.presets {
		names = append(names, name)
	}
	sort.Strings(names)

	meta := make(BehaviorMetaRegistry)
	for _, name := range names {
		for slug, m := range r.presets[name].BehaviorMeta {
			meta[slug] = m
		}
	}
	return meta
}

// Features returns the merged feature declarations from all registered
// presets. Same merge semantics as BehaviorsMeta(): presets are walked in
// alphabetical order and the last declaration of a key wins.
//
// Read on demand rather than copied at install time, so a preset installed
// while the process is running contributes its features to the very next
// resolution with no hook in InstallPreset and nothing persisted.
func (r *PresetRegistry) Features() map[string]entities.FeatureMeta {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.presets))
	for name := range r.presets {
		names = append(names, name)
	}
	sort.Strings(names)

	features := make(map[string]entities.FeatureMeta)
	for _, name := range names {
		for key, m := range r.presets[name].Features {
			features[key] = m
		}
	}
	return features
}

// NewPresetType is a helper to create a PresetResourceType from raw strings.
func NewPresetType(name, slug, desc, ctx, schema string) PresetResourceType {
	pt := PresetResourceType{
		Name:        name,
		Slug:        slug,
		Description: desc,
	}
	if ctx != "" {
		pt.Context = json.RawMessage(ctx)
	}
	if schema != "" {
		pt.Schema = json.RawMessage(schema)
	}
	return pt
}
