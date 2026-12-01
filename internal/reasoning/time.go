package reasoning

import (
	"fmt"
	"strconv"
	"strings"
)

// GenesisConsensusBaseUnix is the deterministic fallback base timestamp (2009-01-03 18:15:05 UTC, Bitcoin genesis)
// used when deriving monotonic consensus timestamps from block height alone in offline/testchain environments (§12).
const GenesisConsensusBaseUnix int64 = 1231006505

// ConsensusTimeForAnchor computes the canonical consensus-bound timestamp T_C(i_k) (§12)
// for an anchored batch at blockHeight (preferring validated header/MTP unix time when > 0,
// otherwise deriving monotonically from blockHeight * 600s above Bitcoin genesis).
func ConsensusTimeForAnchor(blockHeight int64, headerUnix int64) int64 {
	if headerUnix > 0 {
		return headerUnix
	}
	if blockHeight > 0 {
		return GenesisConsensusBaseUnix + blockHeight*600
	}
	return 0
}

// AppendConsensusTimeAtoms appends deterministic Mangle ground atoms `consensus_time(Ref, Tc)` and
// `consensus_height(Ref, H)` to fragment text for an anchored citation (§12).
func AppendConsensusTimeAtoms(ref FragmentRef, blockHeight int64, consensusUnix int64, text string) string {
	if blockHeight <= 0 && consensusUnix <= 0 {
		return text
	}
	tc := ConsensusTimeForAnchor(blockHeight, consensusUnix)
	refKey := strconv.Quote(fmt.Sprintf("%s#%d", ref.Shard, ref.Seq))
	tcAtom := fmt.Sprintf("consensus_time(%s, %s).", refKey, strconv.Quote(strconv.FormatInt(tc, 10)))
	hAtom := fmt.Sprintf("consensus_height(%s, %s).", refKey, strconv.Quote(strconv.FormatInt(blockHeight, 10)))
	trimmed := strings.TrimRight(text, "\n")
	if trimmed == "" {
		return tcAtom + "\n" + hAtom
	}
	return trimmed + "\n" + tcAtom + "\n" + hAtom
}
