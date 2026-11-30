export interface TopicPill {
  text: string
  domainTag: string
  shardSlug: string
}

export async function fetchTopicPills(hint: string): Promise<TopicPill[]> {
  const params = new URLSearchParams()
  params.set('hint', hint.slice(0, 180))
  const res = await fetch(`/v1/topics/cluster?${params.toString()}`)
  if (!res.ok) return []
  const data = (await res.json()) as {
    clusters?: Array<{ cluster: string; clusterTag: string; label: string }>
    related?: Array<{ topic: string }>
  }
  const pills: TopicPill[] = []
  for (const r of data.related ?? []) {
    pills.push({ text: `#${r.topic}`, domainTag: r.topic, shardSlug: r.topic })
  }
  for (const c of data.clusters ?? []) {
    if (c.cluster && c.cluster !== 'general' && c.label) {
      pills.push({ text: c.label, domainTag: c.clusterTag || `cluster:${c.cluster}`, shardSlug: c.cluster })
    }
  }
  return pills.slice(0, 2)
}
