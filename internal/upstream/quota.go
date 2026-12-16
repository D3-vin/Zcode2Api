package upstream

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"zcode2api/internal/store"
)

const QuotaCode = 1005

// Norm normalizes a model id for dead-mark/match comparisons.
func Norm(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// originCodePrefixRe recovers the code from a TRUNCATED head: origin
// bodies put "code" first, so the prefix regex still finds it when the
// 256-byte peek cut the JSON mid-document (live 2026-10-10: a 410-byte
// 3012 body peeked at 256 → strict parse failed → verdict missed → the
// 405 got RELAYED to the client).
var originCodePrefixRe = regexp.MustCompile(`"code"\s*:\s*"?([0-9]+)`)

func originJSONCode(body []byte) int {
	raw := bytesTrimLeft(body)
	if len(raw) == 0 || raw[0] != '{' {
		return 0
	}
	var data struct {
		Code any `json:"code"`
	}
	if json.Unmarshal(raw, &data) != nil {
		if m := originCodePrefixRe.FindSubmatch(raw); m != nil {
			n, _ := strconv.Atoi(string(m[1]))
			return n
		}
		return 0
	}
	switch v := data.Code.(type) {
	case float64:
		return int(v)
	case string:
		n := 0
		for _, c := range v {
			if c < '0' || c > '9' {
				return 0
			}
			n = n*10 + int(c-'0')
		}
		return n
	default:
		return 0
	}
}

func IsQuotaError(body []byte) bool {
	return originJSONCode(body) == QuotaCode
}

const CaptchaFailCode = 3007

func IsCaptchaError(body []byte) bool {
	return originJSONCode(body) == CaptchaFailCode
}

// QuotaFamilyCodes — the Z.AI 429 family meaning quota/usage caps (docs.z.ai
// error table): 1113 arrears; 1308 usage cap; 1309 plan
// expired; 1310 weekly/monthly cap; 1311 plan lacks the model; 1313 fair
// use; 1316-1321 5h/7d caps and sub/enterprise caps. Distinct from the
// transient 429s (1302/1305) — these mean the MODEL is exhausted.
var QuotaFamilyCodes = map[int]bool{
	1113: true, 1308: true, 1309: true, 1310: true, 1311: true, 1313: true,
	1316: true, 1317: true, 1318: true, 1319: true, 1320: true, 1321: true,
}

// IsQuotaFamily429: HTTP 429 whose body code is a quota cap → the account's
// model is exhausted (mark dead for the model, switch account — not a proxy
// rotation and not a cooldown).
func IsQuotaFamily429(status int, body []byte) bool {
	return status == http.StatusTooManyRequests && QuotaFamilyCodes[originJSONCode(body)]
}

// IsAdmissionLimit: 3010 model-admission concurrency limit — the account
// stays usable; the official client waits 1s then 2s and retries the SAME
// account (busy-retry on the same egress).
func IsAdmissionLimit(status int, body []byte) bool {
	if status != http.StatusTooManyRequests {
		return false
	}
	return originJSONCode(body) == 3010
}

func IsSSE(body []byte) bool {
	raw := bytesTrimLeft(body)
	return strings.HasPrefix(string(raw), "event:") || strings.HasPrefix(string(raw), "data:")
}

func ParseModel(body []byte) string {
	var data struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &data)
	return data.Model
}

// usableRemaining is the spendable balance of the requested model.
// Rows of other models are ignored. A plan grant (grant=true) shares the
// show_name but is not a balance origin will spend, so it does not open
// the model. A one_time balance is ignored before effective_at and after
// period_end. A recurring row whose period already ended is stale: the
// snapshot has not rolled, so callers treat the model as still open.
// ok is false when the model has no balance row.
func usableRemaining(ents []map[string]any, model string) (rem, tot int, stale, ok bool) {
	want := Norm(model)
	now := time.Now().Unix()
	rem = -1
	for _, e := range ents {
		if want != "" && Norm(Str(e["name"])) != want {
			continue
		}
		if grant, _ := e["grant"].(bool); grant {
			continue
		}
		ok = true
		if eff := int64(AsInt(e["effective_at"])); eff > now {
			continue
		}
		pe := int64(AsInt(e["period_end"]))
		oneTime := strings.EqualFold(Str(e["period"]), "one_time")
		if oneTime && pe > 0 && pe <= now {
			continue
		}
		r := AsInt(e["remaining"])
		if r > rem {
			rem = r
			tot = AsInt(e["limit"])
		}
		if pe > 0 && pe <= now {
			stale = true
		}
	}
	if rem < 0 {
		rem = 0
	}
	return rem, tot, stale, ok
}

// ModelHasRemaining reports units left on the named entitlement.
// A period_end in the past is not remaining: a chat 1005 is newer than the
// stored snapshot. ok is false when that model is not in the list.
func ModelHasRemaining(ents []map[string]any, model string) (bool, bool) {
	rem, _, _, ok := usableRemaining(ents, model)
	return ok && rem > 0, ok
}

// SpendableRemaining is the current balance of the model. ok is false when
// the model is absent or the period already ended (the snapshot has not
// rolled, so the number is not something to compare against a request).
func SpendableRemaining(ents []map[string]any, model string) (int, bool) {
	rem, _, stale, ok := usableRemaining(ents, model)
	if !ok || stale {
		return 0, false
	}
	return rem, true
}

// EstimateInputTokens is a rough input size: JSON string bytes / 4, plus a
// flat estimate per base64 media payload (so large images/PDFs don't inflate
// the estimate 100x and skip usable accounts).
// ponytail: not origin's tokenizer. Counts keys too, so it runs high.
// A real tokenizer replaces this if the over-count starts skipping accounts
// that would have answered.
func EstimateInputTokens(body []byte) int {
	n := 0
	media := 0
	dec := json.NewDecoder(bytes.NewReader(body))
	type frame struct {
		isObj        bool
		expectKey    bool
		curKey       string
		isSource     bool
		isBase64     bool
		pendingBytes int
	}
	var stack []frame
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				isSrc := false
				if len(stack) > 0 {
					top := &stack[len(stack)-1]
					if top.isObj && top.expectKey {
						top.expectKey = false
					} else if top.isObj && top.curKey == "source" {
						isSrc = true
					}
					top.curKey = ""
				}
				stack = append(stack, frame{isObj: true, expectKey: true, isSource: isSrc})
			case '}':
				if len(stack) > 0 {
					top := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					if top.isSource {
						if top.isBase64 {
							media++
						} else {
							n += top.pendingBytes
						}
					}
				}
			case '[':
				if len(stack) > 0 {
					stack[len(stack)-1].curKey = ""
				}
				stack = append(stack, frame{})
			case ']':
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
			}
		case string:
			if len(stack) > 0 {
				top := &stack[len(stack)-1]
				if top.isObj && top.expectKey {
					top.curKey = t
					top.expectKey = false
					n += len(t)
					continue
				}
				if top.isObj && top.curKey == "type" && t == "base64" {
					top.isBase64 = true
				}
				if top.isSource && top.isObj && top.curKey == "data" {
					top.pendingBytes += len(t)
					top.curKey = ""
					top.expectKey = true
					continue
				}
				top.curKey = ""
				top.expectKey = true
			}
			n += len(t)
		default:
			if len(stack) > 0 && stack[len(stack)-1].isObj {
				stack[len(stack)-1].curKey = ""
				stack[len(stack)-1].expectKey = true
			}
		}
	}
	if n == 0 && media == 0 {
		n = len(body)
	}
	return n/4 + media*1500
}

func FracFromEntitlements(ents []map[string]any, model string) (float64, bool) {
	rem, tot, stale, ok := usableRemaining(ents, model)
	if !ok {
		return 0, false
	}
	if rem > 0 {
		if tot > 0 {
			return float64(rem) / float64(tot), true
		}
		return 1, true
	}
	if stale {
		return 1, true
	}
	return 0, true
}

func PeriodEndFromEntitlements(ents []map[string]any, model string) int64 {
	want := Norm(model)
	for _, e := range ents {
		if want != "" && Norm(Str(e["name"])) != want {
			continue
		}
		return int64(AsInt(e["period_end"]))
	}
	return 0
}

func DeadUntilUnix(ents []map[string]any, model string) int64 {
	now := time.Now().Unix()
	if pe := PeriodEndFromEntitlements(ents, model); pe > now {
		return pe
	}
	return now + 86400
}

func IsEmptyGrant(q store.Quota) bool {
	if q.Remaining > 0 || q.Limit > 0 || len(q.Entitlements) > 0 {
		return false
	}
	p := strings.TrimSpace(q.PlanName)
	return p == "" || strings.EqualFold(p, "Free")
}

func OverloadedJSON() []byte {
	return []byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
}

func CaptchaRequiredJSON() []byte {
	return []byte(`{"type":"error","error":{"type":"captcha_required","message":"captcha solve failed; retry later"}}`)
}

func BodySnip(body []byte, n int) string {
	if n <= 0 {
		n = 400
	}
	raw := body
	if len(raw) > n {
		raw = raw[:n]
	}
	s := strings.ReplaceAll(string(raw), "\r", " ")
	s = strings.ReplaceAll(s, "\n", "\\n")
	var b strings.Builder
	for _, r := range s {
		if r < 128 {
			b.WriteRune(r)
		} else {
			b.WriteByte('?')
		}
	}
	out := b.String()
	if len(body) > n {
		out += " … " + strconv.Itoa(len(body)) + "b"
	}
	if out == "" {
		return "-"
	}
	return out
}

func bytesTrimLeft(b []byte) []byte {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\n' || b[i] == '\r' || b[i] == '\t') {
		i++
	}
	return b[i:]
}

// Str — narrow any-to-string (JSON scalars).
func Str(v any) string {
	if v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

// AsInt — narrow any-to-int (JSON scalars).
func AsInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	default:
		return 0
	}
}
