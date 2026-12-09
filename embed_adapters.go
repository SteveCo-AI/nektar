package nektar

import "embed"

// EmbeddedAdaptersFS bundles the OpenClaw memory-slot plugin and the universal
// agentskills.io SKILL.md directly into the single static Go binary so
// `nektar dock` works offline with zero repo checkout required.
//
//go:embed skills/nektar-memory/SKILL.md
//go:embed .cursor-plugin/rules/nektar-memory.mdc
//go:embed packaging/mcpb/manifest.json.tmpl
//go:embed integrations/openclaw/index.mjs integrations/openclaw/openclaw.plugin.json integrations/openclaw/package.json integrations/openclaw/README.md
var EmbeddedAdaptersFS embed.FS
