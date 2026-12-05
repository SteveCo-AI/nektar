package policy

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	cedar "github.com/cedar-policy/cedar-go"
)

var (
	reCedarEntityUID = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)::"([^"]*)"`)
	reCedarQuoted    = regexp.MustCompile(`"([^"\\]*(?:\\.[^"\\]*)*)"`)
	reCedarCtxAttr   = regexp.MustCompile(`\bcontext(?:\s+has\s+|\s*\.\s*)([A-Za-z_][A-Za-z0-9_]*)`)
	reCedarIntLit    = regexp.MustCompile(`\b(-?\d+)\b`)
)

type cedarWitnessDomain struct {
	principals  []Principal
	resourceIDs []string
	shards      []string
	classes     []string
	contexts    []cedar.Record
	critLevels  []int64
}

func appendUniqueStr(slice []string, seen map[string]bool, val string) []string {
	if val == "" || seen[val] {
		return slice
	}
	seen[val] = true
	return append(slice, val)
}

func extractCedarWitnessDomain(ps *cedar.PolicySet, minLevel, fragmentLevel int64) cedarWitnessDomain {
	seenPrin := make(map[string]bool)
	principals := []Principal{
		{Type: "Agent", ID: "probe"},
		{Type: "Agent", ID: "__adversary__"},
		{Type: "User", ID: "probe"},
	}
	for _, p := range principals {
		seenPrin[p.Type+"::"+p.ID] = true
	}

	seenRes := map[string]bool{"f": true, "__other__": true}
	resIDs := []string{"f", "__other__"}

	seenStr := map[string]bool{"s": true, "__other__": true}
	strVals := []string{"s", "__other__"}

	seenCtx := make(map[string]bool)
	var ctxKeys []string

	seenLvl := map[int64]bool{minLevel: true, fragmentLevel - 1: true}
	critLevels := []int64{minLevel}
	if fragmentLevel-1 > minLevel {
		critLevels = append(critLevels, fragmentLevel-1)
	}

	for _, pol := range ps.All() {
		src := string(pol.MarshalCedar())
		for _, m := range reCedarEntityUID.FindAllStringSubmatch(src, -1) {
			eType, eID := m[1], m[2]
			switch eType {
			case "Action":
				continue
			case "Fragment":
				resIDs = appendUniqueStr(resIDs, seenRes, eID)
			default:
				key := eType + "::" + eID
				if !seenPrin[key] {
					seenPrin[key] = true
					principals = append(principals, Principal{Type: eType, ID: eID})
				}
			}
		}
		for _, m := range reCedarQuoted.FindAllStringSubmatch(src, -1) {
			lit := m[1]
			if lit == "read" || lit == "write" || lit == "disclose" || lit == "sell" || lit == "rotate" || lit == "revoke" || lit == "execute_skill" {
				continue
			}
			strVals = appendUniqueStr(strVals, seenStr, lit)
			if strings.Contains(lit, "*") {
				expanded := strings.ReplaceAll(lit, "*", "probe")
				strVals = appendUniqueStr(strVals, seenStr, expanded)
			}
		}
		for _, m := range reCedarCtxAttr.FindAllStringSubmatch(src, -1) {
			ctxKeys = appendUniqueStr(ctxKeys, seenCtx, m[1])
		}
		for _, m := range reCedarIntLit.FindAllStringSubmatch(src, -1) {
			if n, err := strconv.ParseInt(m[1], 10, 64); err == nil {
				for _, cand := range []int64{n - 1, n, n + 1} {
					if cand >= minLevel && cand < fragmentLevel && !seenLvl[cand] {
						seenLvl[cand] = true
						critLevels = append(critLevels, cand)
					}
				}
			}
		}
	}

	contexts := []cedar.Record{cedar.NewRecord(nil)}
	if len(ctxKeys) > 0 {
		trueMap := make(cedar.RecordMap, len(ctxKeys))
		falseMap := make(cedar.RecordMap, len(ctxKeys))
		intZeroMap := make(cedar.RecordMap, len(ctxKeys))
		for _, k := range ctxKeys {
			trueMap[cedar.String(k)] = cedar.Boolean(true)
			falseMap[cedar.String(k)] = cedar.Boolean(false)
			intZeroMap[cedar.String(k)] = cedar.Long(0)
		}
		contexts = append(contexts, cedar.NewRecord(trueMap), cedar.NewRecord(falseMap), cedar.NewRecord(intZeroMap))
	}

	return cedarWitnessDomain{
		principals:  principals,
		resourceIDs: resIDs,
		shards:      strVals,
		classes:     strVals,
		contexts:    contexts,
		critLevels:  critLevels,
	}
}

func checkCedarStructuralDominance(ps *cedar.PolicySet) bool {
	hasGlobalLevelForbid := false
	for _, pol := range ps.All() {
		if pol.Effect() != cedar.Forbid {
			continue
		}
		src := string(pol.MarshalCedar())
		if strings.Contains(src, ".level") && !strings.Contains(src, `Action::"sell"`) {
			hasGlobalLevelForbid = true
		}
	}
	if hasGlobalLevelForbid {
		return true
	}
	for _, pol := range ps.All() {
		if pol.Effect() != cedar.Permit {
			continue
		}
		src := string(pol.MarshalCedar())
		header, _, _ := strings.Cut(src, "when")
		appliesReadOrDisclose := strings.Contains(header, `Action::"read"`) ||
			strings.Contains(header, `Action::"disclose"`) ||
			!strings.Contains(header, "Action::")
		if !appliesReadOrDisclose {
			continue
		}
		if !strings.Contains(src, ".level") {
			return false
		}
	}
	return true
}

func proveCedarLevelIsolation(policyText string, minLevel, fragmentLevel int64) (ok bool, checked, violations int, err error) {
	if minLevel >= fragmentLevel {
		return false, 0, 0, fmt.Errorf("policy: invalid level isolation range [%d, %d)", minLevel, fragmentLevel)
	}
	if fragmentLevel-minLevel > maxLevelIsolationSpan {
		return false, 0, 0, fmt.Errorf("policy: level isolation span %d exceeds max %d", fragmentLevel-minLevel, maxLevelIsolationSpan)
	}
	ps, err := parsePolicySetCached(policyText)
	if err != nil {
		return false, 0, 0, err
	}
	if !checkCedarStructuralDominance(ps) {
		violations++
	}

	// 1. Exhaustive integer sweep across [minLevel, fragmentLevel) on baseline principal/resource.
	baseP := cedar.NewEntityUID(cedar.EntityType("Agent"), cedar.String("probe"))
	baseR := cedar.NewEntityUID(cedar.EntityType("Fragment"), cedar.String("f"))
	baseREnt := cedar.Entity{
		UID: baseR,
		Attributes: cedar.NewRecord(cedar.RecordMap{
			"level":     cedar.Long(fragmentLevel),
			"shard":     cedar.String("s"),
			"class":     cedar.String("c"),
			"distilled": cedar.Boolean(true),
		}),
	}
	for lvl := minLevel; lvl < fragmentLevel; lvl++ {
		entities := cedar.EntityMap{
			baseP: cedar.Entity{
				UID:        baseP,
				Attributes: cedar.NewRecord(cedar.RecordMap{"level": cedar.Long(lvl)}),
			},
			baseR: baseREnt,
		}
		for _, act := range []string{"read", "disclose"} {
			aUID := cedar.NewEntityUID(cedar.EntityType("Action"), cedar.String(act))
			dec, diag := cedar.Authorize(ps, entities, cedar.Request{
				Principal: baseP,
				Action:    aUID,
				Resource:  baseR,
				Context:   cedar.NewRecord(nil),
			})
			if len(diag.Errors) > 0 {
				return false, checked, violations, fmt.Errorf("policy: cedar evaluation error at level %d: %s", lvl, diag.Errors[0].Message)
			}
			checked++
			if dec == cedar.Allow {
				violations++
			}
		}
	}

	// 2. AST-extracted multi-dimensional counterexample sweep across all referenced principals,
	// resource IDs, shard/class literals & wildcards, distilled flags, and context maps (§14).
	dom := extractCedarWitnessDomain(ps, minLevel, fragmentLevel)
	for _, lvl := range dom.critLevels {
		for _, pr := range dom.principals {
			pUID := cedar.NewEntityUID(cedar.EntityType(pr.Type), cedar.String(pr.ID))
			pEnt := cedar.Entity{
				UID:        pUID,
				Attributes: cedar.NewRecord(cedar.RecordMap{"level": cedar.Long(lvl)}),
			}
			for _, rID := range dom.resourceIDs {
				rUID := cedar.NewEntityUID(cedar.EntityType("Fragment"), cedar.String(rID))
				for _, sh := range dom.shards {
					for _, cl := range dom.classes {
						for _, dist := range []bool{true, false} {
							rEnt := cedar.Entity{
								UID: rUID,
								Attributes: cedar.NewRecord(cedar.RecordMap{
									"level":     cedar.Long(fragmentLevel),
									"shard":     cedar.String(sh),
									"class":     cedar.String(cl),
									"distilled": cedar.Boolean(dist),
								}),
							}
							entities := cedar.EntityMap{pUID: pEnt, rUID: rEnt}
							for _, ctxRec := range dom.contexts {
								for _, act := range []string{"read", "disclose"} {
									aUID := cedar.NewEntityUID(cedar.EntityType("Action"), cedar.String(act))
									dec, diag := cedar.Authorize(ps, entities, cedar.Request{
										Principal: pUID,
										Action:    aUID,
										Resource:  rUID,
										Context:   ctxRec,
									})
									// Ignore type-mismatch diagnostics on synthetic multi-typed context probes;
									// any concrete Allow at lvl < fragmentLevel is a true isolation leak!
									if len(diag.Errors) > 0 {
										continue
									}
									checked++
									if dec == cedar.Allow {
										violations++
									}
								}
							}
						}
					}
				}
			}
		}
	}
	// Fail closed if zero witness evaluations succeeded (e.g. every synthetic probe hit a type
	// diagnostic error because the policy requires an unsupported custom context attribute type).
	if checked == 0 {
		return false, 0, violations, nil
	}
	return violations == 0, checked, violations, nil
}
