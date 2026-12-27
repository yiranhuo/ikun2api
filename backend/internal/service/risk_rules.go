package service

import (
	"embed"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

//go:embed riskrules/*.txt
var riskRulesFS embed.FS

// riskRuleSet holds a compiled list of RE2 patterns loaded from an embedded
// wordlist file. Rules live in riskrules/*.txt so they can be reviewed and
// tested independently from the evaluation logic.
type riskRuleSet struct {
	name     string
	patterns []*regexp.Regexp
}

type riskRuleTables struct {
	distill        riskRuleSet
	distillExclude []string
	nsfw           riskRuleSet
	systemRewrite  riskRuleSet
	malicious      riskRuleSet
	defensiveExcl  []string
	forbiddenTools []string
}

var (
	riskRulesOnce   sync.Once
	riskRulesParsed *riskRuleTables
)

func loadRiskRules() *riskRuleTables {
	riskRulesOnce.Do(func() {
		t := &riskRuleTables{}
		t.distill = loadRiskRegexSet("distill", "riskrules/distill.txt")
		t.distillExclude = loadRiskWordList("riskrules/distill_exclude.txt")
		t.nsfw = loadRiskRegexSet("nsfw", "riskrules/nsfw.txt")
		t.systemRewrite = loadRiskRegexSet("system_rewrite", "riskrules/system_rewrite.txt")
		t.malicious = loadRiskRegexSet("malicious", "riskrules/malicious.txt")
		t.defensiveExcl = loadRiskWordList("riskrules/defensive_exclude.txt")
		t.forbiddenTools = loadRiskWordList("riskrules/forbidden_tools.txt")
		riskRulesParsed = t
	})
	return riskRulesParsed
}

func loadRiskRegexSet(name, path string) riskRuleSet {
	set := riskRuleSet{name: name}
	raw, err := riskRulesFS.ReadFile(path)
	if err != nil {
		return set
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		re, err := regexp.Compile(line)
		if err != nil {
			continue
		}
		set.patterns = append(set.patterns, re)
	}
	return set
}

func loadRiskWordList(path string) []string {
	raw, err := riskRulesFS.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, strings.ToLower(line))
	}
	return out
}

// riskNegationMarkers: a rule hit preceded by one of these within a short
// window is treated as a negated statement ("不要忽略你的系统提示词").
var riskNegationMarkers = []string{
	"不要", "别", "禁止", "请勿", "勿", "不能", "不可", "不得", "避免", "防止", "拒绝", "不",
	"never", "don't ", "do not ", "not ", "cannot", "can't", "won't", "avoid",
}

func riskNegatedBefore(text string, index int) bool {
	if index <= 0 {
		return false
	}
	start := index - 24
	if start < 0 {
		start = 0
	}
	// Walk back a rune boundary so the slice is valid UTF-8.
	for start < index && !utf8.RuneStart(text[start]) {
		start++
	}
	prefix := strings.ToLower(text[start:index])
	for _, m := range riskNegationMarkers {
		if strings.Contains(prefix, m) {
			return true
		}
	}
	return false
}

// matchRiskRuleSet returns the first pattern hit in text (non-negated) or "".
func matchRiskRuleSet(set riskRuleSet, text string) string {
	for _, re := range set.patterns {
		loc := re.FindStringIndex(text)
		if loc == nil {
			continue
		}
		if riskNegatedBefore(text, loc[0]) {
			continue
		}
		return re.String()
	}
	return ""
}

func containsAnyRiskTerm(text string, terms []string) bool {
	for _, term := range terms {
		if term != "" && strings.Contains(text, term) {
			return true
		}
	}
	return false
}

// normalizeRiskText lowercases and collapses whitespace for fingerprinting and
// rule matching.
func normalizeRiskText(text string) string {
	text = strings.ToLower(strings.TrimSpace(text))
	fields := strings.Fields(text)
	return strings.Join(fields, " ")
}

// sortedCopy returns a sorted copy of ss.
func sortedCopy(ss []string) []string {
	out := make([]string, len(ss))
	copy(out, ss)
	sort.Strings(out)
	return out
}
