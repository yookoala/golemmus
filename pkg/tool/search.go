package tool

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// MaxRegexPatternLength is the maximum permitted length for a regex query in
// tool_search (matching Anthropic's tool_search_tool_regex limit).
const MaxRegexPatternLength = 200

const (
	bm25K1           = 1.2
	bm25B            = 0.75
	weightName       = 3.0
	weightSource     = 2.0
	weightDesc       = 1.0
	weightParameters = 1.0
)

// ToolSearchDoc holds the extracted searchable fields of a registered tool.
type ToolSearchDoc struct {
	Name           string
	Source         string
	Description    string
	ParamText      string
	ParamNames     []string
	RequiredParams []string
}

// SearchMatch represents a single ranked search match.
type SearchMatch struct {
	Name  string
	Score float64
}

// BuildToolSearchDoc extracts searchable metadata and parameter summaries from t.
func BuildToolSearchDoc(t Tool, meta ToolMeta) ToolSearchDoc {
	if t == nil {
		return ToolSearchDoc{}
	}
	info := t.Info()
	if info.Function == nil {
		return ToolSearchDoc{}
	}
	paramNames, required, paramText := extractParametersInfo(info.Function.Parameters)
	return ToolSearchDoc{
		Name:           info.Function.Name,
		Source:         meta.Source,
		Description:    info.Function.Description,
		ParamText:      paramText,
		ParamNames:     paramNames,
		RequiredParams: required,
	}
}

func extractParametersInfo(params any) (names []string, required []string, text string) {
	root, ok := params.(map[string]any)
	if !ok || len(root) == 0 {
		return nil, nil, ""
	}
	if reqRaw, ok := root["required"]; ok {
		switch v := reqRaw.(type) {
		case []string:
			required = append(required, v...)
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok && s != "" {
					required = append(required, s)
				}
			}
		}
		sort.Strings(required)
	}
	if props, ok := root["properties"].(map[string]any); ok {
		for k := range props {
			names = append(names, k)
		}
		sort.Strings(names)
	}
	var parts []string
	collectSchemaText(root, &parts)
	return names, required, strings.Join(parts, " ")
}

func collectSchemaText(node map[string]any, parts *[]string) {
	if desc, ok := node["description"].(string); ok && strings.TrimSpace(desc) != "" {
		*parts = append(*parts, desc)
	}
	if enumRaw, ok := node["enum"]; ok {
		switch v := enumRaw.(type) {
		case []string:
			*parts = append(*parts, v...)
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok && s != "" {
					*parts = append(*parts, s)
				}
			}
		}
	}
	if props, ok := node["properties"].(map[string]any); ok {
		keys := make([]string, 0, len(props))
		for k := range props {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			*parts = append(*parts, k)
			if child, ok := props[k].(map[string]any); ok {
				collectSchemaText(child, parts)
			}
		}
	}
	if items, ok := node["items"].(map[string]any); ok {
		collectSchemaText(items, parts)
	}
}

// tokenizeIdentifierText splits text into lowercased identifier-aware tokens,
// handling whitespace, punctuation, snake_case, kebab-case, dot/slash/colon
// separators, and camelCase / PascalCase / acronym boundaries.
func tokenizeIdentifierText(text string) []string {
	if text == "" {
		return nil
	}
	var tokens []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			tokens = append(tokens, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}

	runes := []rune(text)
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if len(cur) > 0 {
			prev := cur[len(cur)-1]
			// Split on lower/digit -> upper boundary (e.g., createPull -> create, Pull).
			if (unicode.IsLower(prev) || unicode.IsDigit(prev)) && unicode.IsUpper(r) {
				flush()
			} else if unicode.IsUpper(prev) && unicode.IsUpper(r) && i+1 < len(runes) && unicode.IsLower(runes[i+1]) {
				// Split acronym before next capitalized word (e.g., HTTPServer -> HTTP, Server).
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return tokens
}

// ParseDirectSelect parses a "select:name1,name2" query.
// Returns (names, true) if query has the "select:" prefix (case-insensitive).
func ParseDirectSelect(query string) ([]string, bool) {
	trimmed := strings.TrimSpace(query)
	if len(trimmed) < len("select:") || !strings.EqualFold(trimmed[:len("select:")], "select:") {
		return nil, false
	}
	rest := trimmed[len("select:"):]
	rawParts := strings.Split(rest, ",")
	seen := make(map[string]bool, len(rawParts))
	var names []string
	for _, part := range rawParts {
		name := strings.TrimSpace(part)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names, true
}

// SearchBM25 ranks docs against query using field-weighted Okapi BM25
// (k1 = 1.2, b = 0.75) with deterministic tie-breaking.
func SearchBM25(docs []ToolSearchDoc, query string, limit int) []SearchMatch {
	if len(docs) == 0 {
		return nil
	}
	queryTokens := tokenizeIdentifierText(query)
	if len(queryTokens) == 0 {
		return nil
	}
	queryLower := strings.ToLower(strings.TrimSpace(query))

	type indexedDoc struct {
		name        string
		weightedTF  map[string]float64
		weightedLen float64
	}

	n := len(docs)
	indexed := make([]indexedDoc, n)
	df := make(map[string]int)
	var totalLen float64

	addField := func(tf map[string]float64, seen map[string]bool, tokens []string, weight float64) float64 {
		for _, tok := range tokens {
			tf[tok] += weight
			seen[tok] = true
		}
		return float64(len(tokens)) * weight
	}

	for i, doc := range docs {
		tf := make(map[string]float64)
		seen := make(map[string]bool)
		var docLen float64
		docLen += addField(tf, seen, tokenizeIdentifierText(doc.Name), weightName)
		docLen += addField(tf, seen, tokenizeIdentifierText(doc.Source), weightSource)
		docLen += addField(tf, seen, tokenizeIdentifierText(doc.Description), weightDesc)
		docLen += addField(tf, seen, tokenizeIdentifierText(doc.ParamText), weightParameters)
		for tok := range seen {
			df[tok]++
		}
		indexed[i] = indexedDoc{
			name:        doc.Name,
			weightedTF:  tf,
			weightedLen: docLen,
		}
		totalLen += docLen
	}
	avgDL := totalLen / float64(n)
	if avgDL == 0 {
		avgDL = 1.0
	}

	var matches []SearchMatch
	for _, doc := range indexed {
		var score float64
		for _, qtok := range queryTokens {
			tf := doc.weightedTF[qtok]
			if tf == 0 {
				continue
			}
			docFreq := df[qtok]
			idf := math.Log((float64(n-docFreq)+0.5)/(float64(docFreq)+0.5) + 1.0)
			denom := tf + bm25K1*(1.0-bm25B+bm25B*(doc.weightedLen/avgDL))
			score += idf * ((tf * (bm25K1 + 1.0)) / denom)
		}
		if score > 0 {
			matches = append(matches, SearchMatch{Name: doc.name, Score: score})
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		iExact := strings.ToLower(matches[i].Name) == queryLower
		jExact := strings.ToLower(matches[j].Name) == queryLower
		if iExact != jExact {
			return iExact
		}
		return matches[i].Name < matches[j].Name
	})

	if limit > 0 && len(matches) > limit {
		matches = matches[:limit]
	}
	return matches
}

// SearchRegex searches docs with a linear-time RE2 regular expression.
// Patterns longer than MaxRegexPatternLength (200) or with invalid syntax
// return an error. Name matches rank above source, description, and parameter
// matches, with lexicographical tie-breaking.
func SearchRegex(docs []ToolSearchDoc, pattern string, limit int) ([]SearchMatch, error) {
	if strings.TrimSpace(pattern) == "" {
		return nil, fmt.Errorf("regex pattern must not be empty")
	}
	if len(pattern) > MaxRegexPatternLength {
		return nil, fmt.Errorf("regex pattern exceeds maximum length of %d characters", MaxRegexPatternLength)
	}
	compiledPattern := pattern
	if !strings.HasPrefix(compiledPattern, "(?") {
		compiledPattern = "(?i)" + compiledPattern
	}
	re, err := regexp.Compile(compiledPattern)
	if err != nil {
		return nil, fmt.Errorf("invalid regex pattern %q: %w", pattern, err)
	}
	if len(docs) == 0 {
		return nil, nil
	}

	var matches []SearchMatch
	for _, doc := range docs {
		var score float64
		if loc := re.FindStringIndex(doc.Name); loc != nil {
			if loc[0] == 0 && loc[1] == len(doc.Name) {
				score = 4.0
			} else {
				score = 3.0
			}
		} else if doc.Source != "" && re.MatchString(doc.Source) {
			score = 2.0
		} else if re.MatchString(doc.Description) || re.MatchString(doc.ParamText) {
			score = 1.0
		}
		if score > 0 {
			matches = append(matches, SearchMatch{Name: doc.Name, Score: score})
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		return matches[i].Name < matches[j].Name
	})

	if limit > 0 && len(matches) > limit {
		matches = matches[:limit]
	}
	return matches, nil
}
