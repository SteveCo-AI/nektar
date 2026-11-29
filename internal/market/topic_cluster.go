package market

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

// ClusterPrefix marks canonical semantic topic cluster tags carried inside existing
// Domains []string fields on WantAd, OfferAd, SellListing, and DirectoryAd.
// Carrying soft multi-cluster tags and dynamically correlated peer topics inside Domains
// preserves 100% nkt1 CBOR wire compatibility while allowing non-hierarchical, emergent
// topic neighborhoods across the 16-lane overlay.
const (
	ClusterPrefix             = "cluster:"
	softClusterMinConfidence  = 0.20
	softClusterMaxMembers     = 3
	peerTopicMinConfidence    = 0.65
	peerTopicMaxCorrelations  = 4
	maxPeerTopicCandidates    = 16
	expandMaxClusterTags      = 2
	expandMaxCorrelatedTopics = 3
)

// TopicMembership represents one soft cluster membership with its calibrated confidence [0,1].
type TopicMembership struct {
	Cluster    string  `json:"cluster"`
	ClusterTag string  `json:"clusterTag"`
	Label      string  `json:"label"`
	Confidence float64 `json:"confidence"`
}

// RelatedTopic represents a flat, non-hierarchical dynamic correlation to a live
// peer topic on the network with its calibrated confidence [0,1].
type RelatedTopic struct {
	Topic      string  `json:"topic"`
	Confidence float64 `json:"confidence"`
	Source     string  `json:"source"` // "jev" | "deterministic"
}

// TopicClassifier is an optional interface implemented by semantic matchers (e.g. *JevMatcher)
// to compute soft probability distributions over canonical clusters and direct noul correlations
// against live peer topics in single System One forward passes.
type TopicClassifier interface {
	ClassifyTopicSoft(ctx context.Context, topic, hint string) ([]TopicMembership, bool)
	CorrelatePeerTopics(ctx context.Context, topic, hint string, peerTopics []string) ([]RelatedTopic, bool)
}

// TopicClusterResult reports a topic's soft multi-cluster memberships and dynamic
// peer-topic correlations (with primary Cluster/Confidence kept for backward compatibility).
type TopicClusterResult struct {
	Topic      string            `json:"topic"`
	Cluster    string            `json:"cluster"`
	ClusterTag string            `json:"clusterTag"`
	Label      string            `json:"label"`
	Confidence float64           `json:"confidence"`
	Source     string            `json:"source"` // "jev" | "deterministic"
	Clusters   []TopicMembership `json:"clusters,omitempty"`
	Related    []RelatedTopic    `json:"related,omitempty"`
}

type topicCacheEntry struct {
	res       TopicClusterResult
	expiresAt time.Time
}

var (
	topicCacheMu  sync.Mutex
	topicCache    = make(map[string]topicCacheEntry)
	topicCacheTTL = 10 * time.Minute
	topicCacheCap = 1024
)

// ClassifyTopic maps a free-form topic (e.g. "calisthenics" or "sports-nutrition") to
// soft multi-cluster memberships using Jev when available and falling back deterministically offline.
func ClassifyTopic(ctx context.Context, matcher Matcher, topic, hint string) TopicClusterResult {
	return ClassifyTopicWithPeers(ctx, matcher, topic, hint, nil)
}

// localTopicCorrelator matches a topic+hint against live Hub peer topic slugs using local embeddings
// (e.g. go-potion Model2Vec) when kev-0.8b is offline. *memory.Service satisfies this interface.
type localTopicCorrelator interface {
	CosineSimilarities(ctx context.Context, query string, candidates []string) ([]float32, bool)
}

const localPeerTopicMinCosine = float32(0.55)

// ClassifyTopicWithPeers computes BOTH soft multi-cluster memberships AND dynamic
// flat correlations against active peerTopics on the network.
func ClassifyTopicWithPeers(ctx context.Context, matcher Matcher, topic, hint string, peerTopics []string) TopicClusterResult {
	return classifyTopicWithPeers(ctx, matcher, nil, topic, hint, peerTopics)
}

// ClassifyTopicWithPeersLocal behaves like ClassifyTopicWithPeers and additionally falls back to
// local vector similarity against peerTopics when kev-0.8b is offline or disabled.
func ClassifyTopicWithPeersLocal(ctx context.Context, matcher Matcher, localScorer localTopicCorrelator, topic, hint string, peerTopics []string) TopicClusterResult {
	return classifyTopicWithPeers(ctx, matcher, localScorer, topic, hint, peerTopics)
}

func classifyTopicWithPeers(ctx context.Context, matcher Matcher, localScorer localTopicCorrelator, topic, hint string, peerTopics []string) TopicClusterResult {
	norm := strings.ToLower(strings.TrimSpace(topic))
	if norm == "" && strings.TrimSpace(hint) == "" {
		norm = "general"
	}
	if strings.HasPrefix(norm, ClusterPrefix) {
		slug := strings.TrimPrefix(norm, ClusterPrefix)
		if spec, ok := clusterBySlug[slug]; ok {
			m := TopicMembership{Cluster: spec.Slug, ClusterTag: ClusterPrefix + spec.Slug, Label: spec.Label, Confidence: 1.0}
			return TopicClusterResult{
				Topic:      norm,
				Cluster:    spec.Slug,
				ClusterTag: ClusterPrefix + spec.Slug,
				Label:      spec.Label,
				Confidence: 1.0,
				Source:     "deterministic",
				Clusters:   []TopicMembership{m},
			}
		}
	}

	// Normalize & bound peer topics for deterministic cache key and Jev fan-out.
	cleanPeers := normalizePeerTopicList(norm, peerTopics)

	useJev := false
	var clf TopicClassifier
	if matcher != nil && matcher.DefaultMode() != AIModeOff {
		if tc, ok := matcher.(TopicClassifier); ok {
			clf = tc
			useJev = true
		}
	}

	hintKey := strings.ToLower(strings.TrimSpace(hint))
	if len(hintKey) > 96 {
		hintKey = hintKey[:96]
	}
	cacheMode := "det"
	if useJev {
		cacheMode = "jev"
	} else if localScorer != nil {
		cacheMode = "local"
	}
	cacheKey := cacheMode + "|" + norm + "|" + hintKey + "|" + strings.Join(cleanPeers, ",")

	now := time.Now()
	topicCacheMu.Lock()
	if ent, ok := topicCache[cacheKey]; ok && now.Before(ent.expiresAt) {
		topicCacheMu.Unlock()
		return ent.res
	}
	topicCacheMu.Unlock()

	var members []TopicMembership
	source := "deterministic"
	if useJev && clf != nil {
		if soft, ok := clf.ClassifyTopicSoft(ctx, norm, hint); ok && len(soft) > 0 {
			members = soft
			source = "jev"
		}
	}
	if len(members) == 0 {
		members = deterministicSoftClusters(norm, hint)
		source = "deterministic"
	}

	related := resolveRelatedPeerTopics(ctx, peerCorrelationInput{
		clf:         clf,
		localScorer: localScorer,
		topic:       norm,
		hint:        hint,
		members:     members,
		cleanPeers:  cleanPeers,
	})

	primary := members[0]
	res := TopicClusterResult{
		Topic:      norm,
		Cluster:    primary.Cluster,
		ClusterTag: primary.ClusterTag,
		Label:      primary.Label,
		Confidence: primary.Confidence,
		Source:     source,
		Clusters:   members,
		Related:    related,
	}

	putTopicCache(cacheKey, res, now)
	return res
}

type peerCorrelationInput struct {
	clf         TopicClassifier
	localScorer localTopicCorrelator
	topic       string
	hint        string
	members     []TopicMembership
	cleanPeers  []string
}

func resolveRelatedPeerTopics(ctx context.Context, in peerCorrelationInput) []RelatedTopic {
	if len(in.cleanPeers) == 0 {
		return nil
	}
	if in.clf != nil {
		if rel, ok := in.clf.CorrelatePeerTopics(ctx, in.topic, in.hint, in.cleanPeers); ok && len(rel) > 0 {
			return rel
		}
	}
	if in.localScorer != nil {
		if rel := localVectorCorrelatePeerTopics(ctx, in.localScorer, in.topic, in.hint, in.cleanPeers); len(rel) > 0 {
			return rel
		}
	}
	return deterministicCorrelatePeerTopics(in.topic, in.members, in.cleanPeers)
}

func localVectorCorrelatePeerTopics(ctx context.Context, scorer localTopicCorrelator, topic, hint string, peerTopics []string) []RelatedTopic {
	if scorer == nil || len(peerTopics) == 0 {
		return nil
	}
	slugClean := strings.NewReplacer("-", " ", "_", " ", "/", " ")
	queryText := strings.TrimSpace(slugClean.Replace(topic) + " " + sanitizeUntrusted(hint, 160))
	if queryText == "" {
		return nil
	}
	candTexts := make([]string, len(peerTopics))
	for i, pt := range peerTopics {
		candTexts[i] = strings.TrimSpace(slugClean.Replace(pt))
	}
	sims, ok := scorer.CosineSimilarities(ctx, queryText, candTexts)
	if !ok || len(sims) != len(peerTopics) {
		return nil
	}
	var out []RelatedTopic
	const span = float64(1.0 - localPeerTopicMinCosine)
	for i, sim := range sims {
		if sim < localPeerTopicMinCosine {
			continue
		}
		conf := peerTopicMinConfidence + ((float64(sim)-float64(localPeerTopicMinCosine))/span)*0.34
		if conf > 0.99 {
			conf = 0.99
		}
		out = append(out, RelatedTopic{
			Topic:      peerTopics[i],
			Confidence: conf,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Confidence != out[j].Confidence {
			return out[i].Confidence > out[j].Confidence
		}
		return out[i].Topic < out[j].Topic
	})
	if len(out) > expandMaxCorrelatedTopics {
		out = out[:expandMaxCorrelatedTopics]
	}
	return out
}

func putTopicCache(cacheKey string, res TopicClusterResult, now time.Time) {
	topicCacheMu.Lock()
	defer topicCacheMu.Unlock()
	if len(topicCache) >= topicCacheCap {
		for k, v := range topicCache {
			if now.After(v.expiresAt) || len(topicCache) >= topicCacheCap {
				delete(topicCache, k)
				if len(topicCache) < topicCacheCap/2 {
					break
				}
			}
		}
	}
	topicCache[cacheKey] = topicCacheEntry{res: res, expiresAt: now.Add(topicCacheTTL)}
}

func normalizePeerTopicList(exclude string, peerTopics []string) []string {
	if len(peerTopics) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(peerTopics))
	out := make([]string, 0, min(len(peerTopics), maxPeerTopicCandidates))
	for _, raw := range peerTopics {
		pt := strings.ToLower(strings.TrimSpace(raw))
		if pt == "" || pt == "*" || pt == exclude || pt == "general" || pt == "notes" || IsClusterDomain(pt) || seen[pt] {
			continue
		}
		seen[pt] = true
		out = append(out, pt)
		if len(out) >= maxPeerTopicCandidates {
			break
		}
	}
	sort.Strings(out)
	return out
}

// ExpandDomainsWithClusters normalizes user domains and appends their soft multi-cluster
// tags (up to top 2 non-general clusters with confidence >= 0.20) so related topics
// converge on shared overlay lanes without strict 1-parent hierarchy.
func ExpandDomainsWithClusters(ctx context.Context, matcher Matcher, domains []string, hint string) []string {
	return ExpandDomainsWithCorrelations(ctx, matcher, domains, hint, nil)
}

// ExpandDomainsWithCorrelations expands user domains with BOTH soft multi-cluster tags
// AND dynamically correlated live peer topics (confidence >= 0.65).
func ExpandDomainsWithCorrelations(ctx context.Context, matcher Matcher, domains []string, hint string, peerTopics []string) []string {
	return ExpandDomainsWithCorrelationsLocal(ctx, matcher, nil, domains, hint, peerTopics)
}

// ExpandDomainsWithCorrelationsLocal expands user domains using Stage-2 kev-0.8b when online
// and falls back to local Model2Vec vector correlation against peerTopics when kev-0.8b is offline.
func ExpandDomainsWithCorrelationsLocal(ctx context.Context, matcher Matcher, localScorer localTopicCorrelator, domains []string, hint string, peerTopics []string) []string {
	seen := make(map[string]bool, len(domains)*3)
	out := make([]string, 0, len(domains)*3)
	var extraTags []string

	for _, raw := range domains {
		d := strings.ToLower(strings.TrimSpace(raw))
		if d == "" {
			continue
		}
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
		if d == "*" || IsClusterDomain(d) {
			continue
		}
		res := ClassifyTopicWithPeersLocal(ctx, matcher, localScorer, d, hint, peerTopics)
		extraTags = appendExpandedDomainTags(extraTags, seen, d, res)
	}
	return append(out, extraTags...)
}

func appendExpandedDomainTags(extraTags []string, seen map[string]bool, d string, res TopicClusterResult) []string {
	addedClusters := 0
	for _, m := range res.Clusters {
		if addedClusters >= expandMaxClusterTags {
			break
		}
		if m.Cluster == "general" && d != "general" {
			continue
		}
		if m.ClusterTag != "" && !seen[m.ClusterTag] {
			seen[m.ClusterTag] = true
			extraTags = append(extraTags, m.ClusterTag)
			addedClusters++
		}
	}
	addedRel := 0
	for _, rel := range res.Related {
		if addedRel >= expandMaxCorrelatedTopics {
			break
		}
		if rel.Confidence < peerTopicMinConfidence {
			continue
		}
		if rel.Topic != "" && !seen[rel.Topic] {
			seen[rel.Topic] = true
			extraTags = append(extraTags, rel.Topic)
			addedRel++
		}
	}
	return extraTags
}

// HasExactUserDomainOverlap reports whether wantDomains and listingDomains share
// at least one non-cluster, non-wildcard user domain (e.g. "calisthenics" == "calisthenics").
func HasExactUserDomainOverlap(wantDomains, listingDomains []string) bool {
	wantSet := make(map[string]bool, len(wantDomains))
	for _, d := range wantDomains {
		n := strings.ToLower(strings.TrimSpace(d))
		if n == "" || n == "*" || IsClusterDomain(n) {
			continue
		}
		wantSet[n] = true
	}
	for _, d := range listingDomains {
		n := strings.ToLower(strings.TrimSpace(d))
		if n == "" || n == "*" || IsClusterDomain(n) {
			continue
		}
		if wantSet[n] {
			return true
		}
	}
	return false
}
