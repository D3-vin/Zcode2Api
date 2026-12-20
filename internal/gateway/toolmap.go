package gateway

// toolmap.go — bidirectional client <-> official ZCode 4.2.1 tool mapper.
//
// The official 4.2.1 contracts below were extracted from the released
// ZCode-4.2.1-linux-x64.AppImage bundle (resources/glm/zcode.cjs) by probing
// the internal eslint-free Zod schemas and descriptions; see
// assets/zcode_421_tools.json.  Mapping is opt-in (config.ToolMapMode) and
// defaults to off so existing clients keep the exact legacy pass-through.
//
// Modes:
//   off   — nothing changes
//   names — known client aliases are renamed to official tool names and get
//           the official description; the client schema/arguments stay intact
//   auto  — full official 4.2.1 name + description + input_schema when the
//           client schema is compatible (all official required fields are
//           coverable via a small argument field map); otherwise exact
//           official names fall back to names-only and unknown/incompatible
//           aliases are left completely untouched
//   full  — same guarded substitution as auto; incompatible tools still fall
//           back safely instead of breaking tool-calling
//
// MCP tools (mcp__*), namespaced/custom tools and tools absent from the alias
// table are never touched.  Tool calls in assistant history and tool_choice
// are renamed in the request direction; tool_use names/arguments in the
// downstream response (Anthropic JSON/SSE and OpenAI chat completions) are
// mapped back to the client's original names/schema.

import (
	_ "embed"
	"encoding/json"
	"strings"
	"sync"
	"unicode"

	"zcode2api/internal/upstream"
)

//go:embed assets/zcode_421_tools.json
var embeddedZcode421Tools []byte

type OfficialToolContract struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

type zcodeToolsAsset struct {
	Tools    map[string]OfficialToolContract `json:"tools"`
	Variants map[string]OfficialToolContract `json:"variants"`
}

var (
	zcodeToolsOnce       sync.Once
	zcodeToolsCatalog    map[string]OfficialToolContract
	zcodeToolsVariants   map[string]OfficialToolContract
	zcodeToolsCatalogErr error
)

func officialToolCatalog() (map[string]OfficialToolContract, error) {
	zcodeToolsOnce.Do(func() {
		var asset zcodeToolsAsset
		zcodeToolsCatalogErr = json.Unmarshal(embeddedZcode421Tools, &asset)
		if zcodeToolsCatalogErr == nil {
			zcodeToolsCatalog = asset.Tools
			zcodeToolsVariants = asset.Variants
		}
	})
	return zcodeToolsCatalog, zcodeToolsCatalogErr
}

// modelSupportsPdf421 mirrors the 4.2.1 resolved model properties
// (modelRules + providerSiteRules) for the chat models this gateway serves.
func modelSupportsPdf421(model string) bool {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "glm-5.4", "glm-5.3-flash":
		return true
	}
	return false
}

// officialContractFor returns the exact 4.2.1 contract for an official tool,
// selecting the model-dependent variant where the bundle does: Read adds the
// `pages` field + PDF line when supportsPdf=true; Bash uses the embedded-
// search wording on desktop (embeddedSearchBranchEnabled defaults true).
func officialContractFor(official, model string) (OfficialToolContract, bool) {
	catalog, err := officialToolCatalog()
	if err != nil {
		return OfficialToolContract{}, false
	}
	if official == "Read" && modelSupportsPdf421(model) {
		if v, ok := zcodeToolsVariants["ReadPdf"]; ok {
			v.Name = official
			return v, true
		}
	}
	if official == "Bash" {
		if v, ok := zcodeToolsVariants["BashEmbedded"]; ok {
			v.Name = official
			return v, true
		}
	}
	c, ok := catalog[official]
	return c, ok
}

// toolAliasSpec describes one official tool and how client tool names / client
// argument fields map onto it.  Fields maps official field name -> candidate
// client field names in priority order; candidates are only used when the
// client schema actually declares one of them.
type toolAliasSpec struct {
	Official string
	Aliases  []string
	Fields   map[string][]string
}

var toolAliasSpecs = []toolAliasSpec{
	{
		Official: "Read",
		Aliases:  []string{"read_file", "readfile", "view_file", "file_read", "read_text_file", "cat_file"},
		Fields: map[string][]string{
			"file_path": {"file_path", "path", "filepath", "file", "filename", "target_file"},
			"offset":    {"offset", "start_line", "startline", "from_line", "line"},
			"limit":     {"limit", "max_lines", "maxlines", "num_lines", "count", "lines"},
		},
	},
	{
		Official: "Write",
		Aliases:  []string{"write_file", "writefile", "file_write", "create_file", "save_file"},
		Fields: map[string][]string{
			"file_path": {"file_path", "path", "filepath", "file", "filename", "target_file"},
			"content":   {"content", "text", "contents", "data", "body"},
		},
	},
	{
		Official: "Edit",
		Aliases:  []string{"edit_file", "editfile", "str_replace", "str_replace_editor", "replace_in_file", "replace_file", "apply_edit"},
		Fields: map[string][]string{
			"file_path":   {"file_path", "path", "filepath", "file", "filename", "target_file"},
			"old_string":  {"old_string", "old_str", "oldString", "search", "find", "target"},
			"new_string":  {"new_string", "new_str", "newString", "replace", "replacement"},
			"replace_all": {"replace_all", "replaceAll", "global", "all"},
		},
	},
	{
		Official: "Bash",
		Aliases:  []string{"bash", "shell", "run_command", "execute_command", "exec", "terminal", "run_shell_command", "bash_command", "execute_bash"},
		Fields: map[string][]string{
			"command":                   {"command", "cmd", "script", "shell_command", "code"},
			"timeout":                   {"timeout", "timeout_ms", "timeoutMs"},
			"description":               {"description", "summary", "title"},
			"run_in_background":         {"run_in_background", "runInBackground", "background"},
			"dangerouslyDisableSandbox": {"dangerouslyDisableSandbox", "dangerously_disable_sandbox"},
		},
	},
	{
		Official: "Glob",
		Aliases:  []string{"glob", "list_files", "find_files", "file_search", "find_by_name", "glob_files"},
		Fields: map[string][]string{
			"pattern": {"pattern", "glob", "glob_pattern", "query"},
			"path":    {"path", "directory", "dir", "cwd", "root"},
		},
	},
	{
		Official: "Grep",
		Aliases:  []string{"grep", "ripgrep", "rg", "search_content", "search_code", "content_search", "grep_search"},
		Fields: map[string][]string{
			"pattern":     {"pattern", "query", "regex", "search", "regexp"},
			"path":        {"path", "directory", "dir", "cwd"},
			"glob":        {"glob", "include", "file_glob"},
			"output_mode": {"output_mode", "outputMode", "mode"},
			"head_limit":  {"head_limit", "headLimit", "limit"},
			"offset":      {"offset", "skip"},
		},
	},
	{
		Official: "WebFetch",
		Aliases:  []string{"web_fetch", "webfetch", "fetch_url", "fetch", "url_fetch"},
		Fields: map[string][]string{
			"url":    {"url", "uri", "link"},
			"prompt": {"prompt", "query", "question"},
		},
	},
	{
		Official: "WebSearch",
		Aliases:  []string{"web_search", "websearch", "search_web"},
		Fields: map[string][]string{
			"query":           {"query", "q", "search_query", "searchQuery"},
			"allowed_domains": {"allowed_domains", "allowedDomains"},
			"blocked_domains": {"blocked_domains", "blockedDomains"},
		},
	},
	{
		Official: "TodoWrite",
		Aliases:  []string{"todo_write", "todowrite", "update_todo_list", "manage_todos", "write_todo", "write_todos"},
		Fields: map[string][]string{
			"todos": {"todos", "items", "tasks", "list"},
		},
	},
	{
		Official: "TodoRead",
		Aliases:  []string{"todo_read", "todoread", "read_todo_list", "get_todos", "get_todo_list"},
	},
	{
		Official: "AskUserQuestion",
		Aliases:  []string{"ask_user_question", "askuserquestion", "ask_user", "ask_question"},
		Fields: map[string][]string{
			"questions": {"questions", "items"},
		},
	},
	{
		Official: "Agent",
		Aliases:  []string{"agent", "task", "launch_agent", "subagent", "delegate", "spawn_agent"},
		Fields: map[string][]string{
			"description":   {"description", "summary", "title"},
			"prompt":        {"prompt", "task", "message", "instruction"},
			"subagent_type": {"subagent_type", "subagentType", "agent_type", "agentType", "type"},
		},
	},
	{
		Official: "Skill",
		Aliases:  []string{"skill", "use_skill", "load_skill"},
		Fields: map[string][]string{
			"skill": {"skill", "name", "skill_name", "skillName"},
			"args":  {"args", "arguments", "input"},
		},
	},
}

var toolAliasIndex = buildToolAliasIndex()

func buildToolAliasIndex() map[string]*toolAliasSpec {
	m := make(map[string]*toolAliasSpec)
	for i := range toolAliasSpecs {
		sp := &toolAliasSpecs[i]
		names := append([]string{sp.Official}, sp.Aliases...)
		for _, n := range names {
			k := normalizeToolKey(n)
			if k == "" {
				continue
			}
			if _, exists := m[k]; !exists {
				m[k] = sp
			}
		}
	}
	return m
}

// normalizeToolKey lowercases and strips separators so read_file, read-file
// and readFile all resolve to the same alias key.
func normalizeToolKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isReservedToolName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return strings.HasPrefix(lower, "mcp__") ||
		strings.HasPrefix(lower, "mcp_") ||
		strings.HasPrefix(lower, "mcp-") ||
		strings.HasPrefix(lower, "mcp:") ||
		strings.ContainsAny(name, "/:")
}

func lookupToolAlias(name string) *toolAliasSpec {
	if strings.TrimSpace(name) == "" || isReservedToolName(name) {
		return nil
	}
	return toolAliasIndex[normalizeToolKey(name)]
}

type toolMapEntry struct {
	ClientName    string
	OfficialName  string
	Full          bool
	TransformArgs bool
	reverse       map[string]string // official field -> client field
	officialProps map[string]bool
}

// ToolMap is the per-request mapping plan.  It is also used to translate
// upstream tool_use names/arguments back to the client's original contract.
type ToolMap struct {
	Mode       string
	byClient   map[string]*toolMapEntry // normalized client name -> entry
	byOfficial map[string]*toolMapEntry // normalized official name -> entry
	entries    []*toolMapEntry
}

func (tm *ToolMap) HasMappings() bool {
	return tm != nil && len(tm.entries) > 0
}

func (tm *ToolMap) addEntry(e *toolMapEntry) {
	if tm == nil || e == nil {
		return
	}
	tm.entries = append(tm.entries, e)
	ck := normalizeToolKey(e.ClientName)
	ok := normalizeToolKey(e.OfficialName)
	if ck != "" {
		tm.byClient[ck] = e
	}
	if ok != "" {
		tm.byOfficial[ok] = e
	}
}

func (tm *ToolMap) entryByOfficial(name string) *toolMapEntry {
	if tm == nil {
		return nil
	}
	return tm.byOfficial[normalizeToolKey(name)]
}

func (tm *ToolMap) entryByClient(name string) *toolMapEntry {
	if tm == nil {
		return nil
	}
	return tm.byClient[normalizeToolKey(name)]
}

// applyToolMapRequest mutates an Anthropic-shaped request document in place
// (tools, tool_choice and assistant tool_use history) and returns the plan
// needed to translate the response back.  It never fails the request.
func applyToolMapRequest(obj *orderedDoc, mode, model string) *ToolMap {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if obj == nil || mode == "" || mode == "off" || mode == "none" {
		return nil
	}
	catalog, err := officialToolCatalog()
	if err != nil || len(catalog) == 0 {
		return nil
	}
	tv, ok := obj.Get("tools")
	if !ok {
		return nil
	}
	tools, ok := tv.([]any)
	if !ok || len(tools) == 0 {
		return nil
	}
	tm := &ToolMap{
		Mode:       mode,
		byClient:   map[string]*toolMapEntry{},
		byOfficial: map[string]*toolMapEntry{},
	}
	usedOfficial := map[string]string{} // normalized official -> client name

	for _, item := range tools {
		td, ok := item.(*orderedDoc)
		if !ok {
			continue
		}
		nv, ok := td.Get("name")
		clientName, _ := nv.(string)
		clientName = strings.TrimSpace(clientName)
		if clientName == "" {
			continue
		}
		spec := lookupToolAlias(clientName)
		if spec == nil {
			continue
		}
		contract, ok := officialContractFor(spec.Official, model)
		if !ok {
			contract, ok = catalog[spec.Official]
			if !ok {
				continue
			}
		}
		normOfficial := normalizeToolKey(spec.Official)
		if prev, exists := usedOfficial[normOfficial]; exists && !strings.EqualFold(prev, clientName) {
			// Collision: two client tools would map to the same official
			// name.  Leave the later one untouched rather than make the
			// response ambiguous.
			continue
		}

		if mode == "names" {
			e := &toolMapEntry{ClientName: clientName, OfficialName: spec.Official}
			tm.addEntry(e)
			usedOfficial[normOfficial] = clientName
			td.Set("name", spec.Official)
			if contract.Description != "" {
				td.Set("description", contract.Description)
			}
			continue
		}

		props, hasSchema := toolSchemaProps(td)
		officialProps, officialRequired := contractSchemaShape(contract.InputSchema)
		reverse, covered := buildReverseFields(spec, officialProps, officialRequired, props, hasSchema)
		if !covered {
			if strings.EqualFold(clientName, spec.Official) {
				// Exact official name but an unexpected schema: keep the
				// client's schema/arguments, only align the description.
				e := &toolMapEntry{ClientName: clientName, OfficialName: spec.Official}
				tm.addEntry(e)
				usedOfficial[normOfficial] = clientName
				td.Set("name", spec.Official)
				if contract.Description != "" {
					td.Set("description", contract.Description)
				}
			}
			// Aliased/incompatible tool: leave it completely untouched.
			continue
		}

		transform := false
		for _, f := range officialProps {
			c, ok := reverse[f]
			if !ok || c != f {
				transform = true
				break
			}
		}
		e := &toolMapEntry{
			ClientName:    clientName,
			OfficialName:  spec.Official,
			Full:          true,
			TransformArgs: transform,
			reverse:       reverse,
			officialProps: officialPropSet(officialProps),
		}
		tm.addEntry(e)
		usedOfficial[normOfficial] = clientName
		td.Set("name", spec.Official)
		if contract.Description != "" {
			td.Set("description", contract.Description)
		}
		if schemaDoc, err := schemaToOrderedDoc(contract.InputSchema); err == nil {
			td.Set("input_schema", schemaDoc)
		}
	}

	if len(tm.entries) == 0 {
		return nil
	}
	tm.mapToolChoice(obj)
	tm.mapAssistantHistory(obj)
	return tm
}

// toolSchemaProps extracts property names from a tool's input_schema.
func toolSchemaProps(tool *orderedDoc) (map[string]bool, bool) {
	raw, ok := tool.Get("input_schema")
	if !ok {
		return nil, false
	}
	sd, ok := raw.(*orderedDoc)
	if !ok {
		return nil, false
	}
	pv, ok := sd.Get("properties")
	if !ok {
		return map[string]bool{}, true
	}
	pd, ok := pv.(*orderedDoc)
	if !ok {
		return nil, false
	}
	props := make(map[string]bool, len(pd.keys))
	for _, k := range pd.keys {
		props[k] = true
	}
	return props, true
}

func contractSchemaShape(schema map[string]any) (props []string, required []string) {
	if schema == nil {
		return nil, nil
	}
	if pm, ok := schema["properties"].(map[string]any); ok {
		for k := range pm {
			props = append(props, k)
		}
		sortStrings(props)
	}
	if rv, ok := schema["required"].([]any); ok {
		for _, x := range rv {
			if s, ok := x.(string); ok {
				required = append(required, s)
			}
		}
	} else if rs, ok := schema["required"].([]string); ok {
		required = append(required, rs...)
	}
	return props, required
}

func sortStrings(s []string) {
	// tiny insertion sort keeps this file dependency-light and deterministic
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func officialPropSet(props []string) map[string]bool {
	m := make(map[string]bool, len(props))
	for _, p := range props {
		m[p] = true
	}
	return m
}

func camelVariant(field string) string {
	parts := strings.Split(field, "_")
	if len(parts) < 2 {
		return ""
	}
	var b strings.Builder
	b.WriteString(parts[0])
	for _, p := range parts[1:] {
		if p == "" {
			continue
		}
		b.WriteString(strings.ToUpper(p[:1]) + p[1:])
	}
	return b.String()
}

func snakeVariant(field string) string {
	var b strings.Builder
	for i, r := range field {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func fieldCandidates(spec *toolAliasSpec, official string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if spec != nil {
		for _, c := range spec.Fields[official] {
			add(c)
		}
	}
	add(official)
	if c := camelVariant(official); c != "" {
		add(c)
	}
	if s := snakeVariant(official); s != "" {
		add(s)
	}
	return out
}

func buildReverseFields(spec *toolAliasSpec, officialProps, officialRequired []string, clientProps map[string]bool, hasSchema bool) (map[string]string, bool) {
	reverse := map[string]string{}
	if !hasSchema {
		// No usable client schema: only tools with no required arguments can
		// be safely replaced by the official contract.
		if len(officialRequired) > 0 {
			return nil, false
		}
		for _, f := range officialProps {
			reverse[f] = f
		}
		return reverse, true
	}
	for _, f := range officialProps {
		cands := fieldCandidates(spec, f)
		found := ""
		for _, c := range cands {
			if clientProps[c] {
				found = c
				break
			}
		}
		if found != "" {
			reverse[f] = found
		}
	}
	for _, req := range officialRequired {
		if _, ok := reverse[req]; !ok {
			return nil, false
		}
	}
	return reverse, true
}

func schemaToOrderedDoc(schema map[string]any) (*orderedDoc, error) {
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	return parseOrdered(raw)
}

func (tm *ToolMap) mapToolChoice(obj *orderedDoc) {
	tv, ok := obj.Get("tool_choice")
	if !ok {
		return
	}
	td, ok := tv.(*orderedDoc)
	if !ok {
		return
	}
	typ, _ := td.Get("type")
	ts, _ := typ.(string)
	switch ts {
	case "tool":
		if nv, ok := td.Get("name"); ok {
			if name, ok := nv.(string); ok {
				if e := tm.entryByClient(name); e != nil {
					td.Set("name", e.OfficialName)
				}
			}
		}
	case "function":
		// tolerate OpenAI-shaped {type:function, function:{name}} if it
		// reaches this layer
		if fv, ok := td.Get("function"); ok {
			if fd, ok := fv.(*orderedDoc); ok {
				if nv, ok := fd.Get("name"); ok {
					if name, ok := nv.(string); ok {
						if e := tm.entryByClient(name); e != nil {
							fd.Set("name", e.OfficialName)
							td.Set("function", fd)
						}
					}
				}
			}
		}
	}
}

func (tm *ToolMap) mapAssistantHistory(obj *orderedDoc) {
	mv, ok := obj.Get("messages")
	if !ok {
		return
	}
	msgs, ok := mv.([]any)
	if !ok {
		return
	}
	for _, item := range msgs {
		md, ok := item.(*orderedDoc)
		if !ok {
			continue
		}
		roleV, _ := md.Get("role")
		if role, _ := roleV.(string); role != "assistant" {
			continue
		}
		cv, ok := md.Get("content")
		if !ok {
			continue
		}
		blocks, ok := cv.([]any)
		if !ok {
			continue
		}
		for _, b := range blocks {
			bd, ok := b.(*orderedDoc)
			if !ok {
				continue
			}
			bt, _ := bd.Get("type")
			if typ, _ := bt.(string); typ != "tool_use" {
				continue
			}
			nv, _ := bd.Get("name")
			name, _ := nv.(string)
			if e := tm.entryByClient(name); e != nil {
				bd.Set("name", e.OfficialName)
			}
		}
	}
}

// MapResponseToolName maps an upstream official tool name back to the client.
func (tm *ToolMap) MapResponseToolName(name string) string {
	if e := tm.entryByOfficial(name); e != nil {
		return e.ClientName
	}
	return name
}

// MapResponseInput converts upstream official arguments back to the client's
// client-side field names when the full schema substitution is active.
func (tm *ToolMap) MapResponseInput(officialName string, input any) any {
	e := tm.entryByOfficial(officialName)
	if e == nil || !e.Full {
		return input
	}
	var m map[string]any
	switch v := input.(type) {
	case map[string]any:
		m = v
	case *orderedDoc:
		raw := v.MarshalPython()
		if json.Unmarshal(raw, &m) != nil {
			return input
		}
	default:
		return input
	}
	out := make(map[string]any, len(m))
	for k, val := range m {
		if target, ok := e.reverse[k]; ok {
			out[target] = val
			continue
		}
		if e.officialProps[k] {
			// Known official field the client schema does not have.
			continue
		}
		out[k] = val // preserve unknown/extra fields verbatim
	}
	return out
}

// RewriteArgumentString converts a serialized official tool input JSON string
// back to the client's schema.  Unparseable or non-object input is returned
// unchanged so a malformed stream never loses the user's tool result.
func (tm *ToolMap) RewriteArgumentString(officialName, raw string) string {
	e := tm.entryByOfficial(officialName)
	if e == nil || !e.Full {
		return raw
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = "{}"
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return raw
	}
	m, ok := v.(map[string]any)
	if !ok {
		return raw
	}
	out := tm.MapResponseInput(officialName, m)
	b, err := json.Marshal(out)
	if err != nil {
		return raw
	}
	return string(b)
}

// RewriteOpenAIToolCalls rewrites the collected OpenAI tool_calls array in
// place (used when the client asked for stream=false but the origin answered
// with SSE and collectAnthropic assembled the calls).
func (tm *ToolMap) RewriteOpenAIToolCalls(tools []any) {
	if tm == nil {
		return
	}
	for _, t := range tools {
		m, ok := t.(map[string]any)
		if !ok {
			continue
		}
		fn, ok := m["function"].(map[string]any)
		if !ok {
			continue
		}
		name, _ := fn["name"].(string)
		e := tm.entryByOfficial(name)
		if e == nil {
			continue
		}
		fn["name"] = e.ClientName
		if e.Full {
			if args, ok := fn["arguments"].(string); ok {
				fn["arguments"] = tm.RewriteArgumentString(name, args)
			}
		}
	}
}

// anthEventRewriter rewrites Anthropic SSE / async chunk event payloads.
type anthToolStream struct {
	officialName string
	entry        *toolMapEntry
	transform    bool
	buffer       strings.Builder
}

type anthEventRewriter struct {
	tm    *ToolMap
	tools map[int]*anthToolStream
}

func newAnthEventRewriter(tm *ToolMap) *anthEventRewriter {
	return &anthEventRewriter{tm: tm, tools: map[int]*anthToolStream{}}
}

func intValue(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case json.Number:
		n, _ := t.Int64()
		return int(n)
	case int:
		return t
	case int64:
		return int(t)
	case string:
		var n int
		_ = json.Unmarshal([]byte(t), &n)
		return n
	}
	return 0
}

func stringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return upstream.Str(v)
}

// Rewrite transforms one Anthropic event map.  It may return zero (suppressed
// tool delta), one, or two (materialized input delta + original stop) events.
func (r *anthEventRewriter) Rewrite(data map[string]any) []map[string]any {
	if r == nil || r.tm == nil || data == nil {
		return []map[string]any{data}
	}
	typ := stringValue(data["type"])
	switch typ {
	case "content_block_start":
		cb, _ := data["content_block"].(map[string]any)
		if cb != nil && stringValue(cb["type"]) == "tool_use" {
			official := stringValue(cb["name"])
			if e := r.tm.entryByOfficial(official); e != nil {
				cb["name"] = e.ClientName
				if e.Full && e.TransformArgs {
					idx := intValue(data["index"])
					r.tools[idx] = &anthToolStream{officialName: official, entry: e, transform: true}
					if _, ok := cb["input"]; ok {
						cb["input"] = map[string]any{}
					}
				}
			}
		}
		return []map[string]any{data}
	case "content_block_delta":
		idx := intValue(data["index"])
		if st := r.tools[idx]; st != nil && st.transform {
			if d, ok := data["delta"].(map[string]any); ok && stringValue(d["type"]) == "input_json_delta" {
				st.buffer.WriteString(stringValue(d["partial_json"]))
				return nil
			}
		}
		return []map[string]any{data}
	case "content_block_stop":
		idx := intValue(data["index"])
		if st := r.tools[idx]; st != nil && st.transform {
			delete(r.tools, idx)
			converted := r.tm.RewriteArgumentString(st.officialName, st.buffer.String())
			delta := map[string]any{
				"type":  "content_block_delta",
				"index": data["index"],
				"delta": map[string]any{
					"type":         "input_json_delta",
					"partial_json": converted,
				},
			}
			return []map[string]any{delta, data}
		}
		return []map[string]any{data}
	}
	return []map[string]any{data}
}
