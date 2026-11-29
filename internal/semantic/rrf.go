package semantic

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

const (
	// DefaultRRFK is the standard Reciprocal Rank Fusion dampening constant (Cormack et al., 2009).
	DefaultRRFK = 60.0
	bm25K1      = 1.2
	bm25B       = 0.75
)

// ScoredKey pairs a fragment key with its fused relevance score and contributing rank provenance.
type ScoredKey struct {
	Key        VectorKey
	Score      float64
	HasKeyword bool
	HasVector  bool
}

// TextDoc supplies decrypted text for pure-Go in-memory BM25 scoring on private CLKA shards.
type TextDoc struct {
	Key  VectorKey
	Text string
}

// FuseRRF combines 0-based keyword ranks and 0-based semantic vector ranks via Reciprocal Rank Fusion:
// score(d) = 1/(k + rank_kw + 1) + 1/(k + rank_vec + 1). Results are deterministically ordered.
func FuseRRF(keywordRanks, vectorRanks map[VectorKey]int, k float64) []ScoredKey {
	if k <= 0 {
		k = DefaultRRFK
	}
	combined := make(map[VectorKey]ScoredKey, len(keywordRanks)+len(vectorRanks))
	for key, rank := range keywordRanks {
		if rank < 0 {
			continue
		}
		entry := combined[key]
		entry.Key = key
		entry.Score += 1.0 / (k + float64(rank+1))
		entry.HasKeyword = true
		combined[key] = entry
	}
	for key, rank := range vectorRanks {
		if rank < 0 {
			continue
		}
		entry := combined[key]
		entry.Key = key
		entry.Score += 1.0 / (k + float64(rank+1))
		entry.HasVector = true
		combined[key] = entry
	}
	out := make([]ScoredKey, 0, len(combined))
	for _, entry := range combined {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if math.Abs(out[i].Score-out[j].Score) > 1e-12 {
			return out[i].Score > out[j].Score
		}
		if out[i].Key.Shard != out[j].Key.Shard {
			return out[i].Key.Shard < out[j].Key.Shard
		}
		return out[i].Key.Seq > out[j].Key.Seq
	})
	return out
}

// ScoreInMemoryBM25 computes lightweight Okapi BM25 scores in pure Go over decrypted private CLKA docs
// and returns a 0-based rank map for every document matching at least one query token.
func ScoreInMemoryBM25(query string, docs []TextDoc) map[VectorKey]int {
	qTerms := tokenizeBM25(query)
	if len(qTerms) == 0 || len(docs) == 0 {
		return nil
	}
	qSet := make(map[string]struct{}, len(qTerms))
	for _, t := range qTerms {
		qSet[t] = struct{}{}
	}

	type docStats struct {
		key    VectorKey
		length int
		tf     map[string]int
	}
	df := make(map[string]int, len(qSet))
	parsed := make([]docStats, 0, len(docs))
	totalLen := 0

	for _, d := range docs {
		toks := tokenizeBM25(d.Text)
		totalLen += len(toks)
		tf := make(map[string]int)
		for _, tok := range toks {
			if _, want := qSet[tok]; want {
				tf[tok]++
			}
		}
		if len(tf) == 0 {
			continue
		}
		for term := range tf {
			df[term]++
		}
		parsed = append(parsed, docStats{key: d.Key, length: len(toks), tf: tf})
	}
	if len(parsed) == 0 {
		return nil
	}

	nDocs := float64(len(docs))
	avgDL := float64(totalLen) / nDocs
	if avgDL <= 0 {
		avgDL = 1.0
	}

	type scored struct {
		key   VectorKey
		score float64
	}
	scores := make([]scored, 0, len(parsed))
	for _, d := range parsed {
		var s float64
		dl := float64(d.length)
		for term, freq := range d.tf {
			docFreq := float64(df[term])
			idf := math.Log(1.0 + (nDocs-docFreq+0.5)/(docFreq+0.5))
			f := float64(freq)
			denom := f + bm25K1*(1.0-bm25B+bm25B*(dl/avgDL))
			s += idf * (f * (bm25K1 + 1.0)) / denom
		}
		if s > 0 {
			scores = append(scores, scored{key: d.key, score: s})
		}
	}
	sort.Slice(scores, func(i, j int) bool {
		if math.Abs(scores[i].score-scores[j].score) > 1e-12 {
			return scores[i].score > scores[j].score
		}
		if scores[i].key.Shard != scores[j].key.Shard {
			return scores[i].key.Shard < scores[j].key.Shard
		}
		return scores[i].key.Seq > scores[j].key.Seq
	})

	ranks := make(map[VectorKey]int, len(scores))
	for idx, sc := range scores {
		ranks[sc.key] = idx
	}
	return ranks
}

func tokenizeBM25(text string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		tok := cur.String()
		cur.Reset()
		if len(tok) >= 2 {
			out = append(out, tok)
		}
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(unicode.ToLower(r))
		} else {
			flush()
		}
	}
	flush()
	return out
}
