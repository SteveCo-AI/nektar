---------------------------- MODULE AORG ----------------------------
(* AGT-008 / arXiv:2506.13246 §7–§8, §15–§18: model of the append-only reasoning graph
   (internal/core, internal/reasoning, internal/memory) with MPE-committed sub-claims
   per vertex K_i and claim-granular refinements/derivations. Checked with TLC.

   Each vertex K_i commits 1..2 atomic sub-claims \phi_{i,c} in its internal Merkle
   Proof Entity M_i; derived vertices cite claim-granular premises <<v, c>>; refinements
   invalidate a targeted claim <<oldV, oldC>> (never deleting oldV) and transitively
   invalidate derived claims depending on <<oldV, oldC>> while preserving unaffected
   sibling claims in oldV.

   Invariants checked:
     Acyclic          — every premise <<pV, pC>> precedes the vertex citing it (AOR-003)
     Traceable        — every derived vertex reaches an episode claim (AOR-007/008b)
     AppendOnly       — sealed vertices never change (AOR-006 finality)
     NoDeleteOnRefine — refinement adds an invalidation, keeps the old vertex (AOR-008a)
     ViewSound        — CurrentView never contains a directly or transitively invalidated claim *)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS MaxV,              \* bound on vertices for model checking
          Kinds,             \* {"episode", "derived", "refinement"}
          AllowSealedTamper  \* FALSE = implementation; TRUE = mutant that must violate AppendOnly

VARIABLES log,               \* Seq of [kind, claims: 1..2, prem: SUBSET (1..MaxV \X 1..2), refines: {<<v,c>>} \cup {<<0,0>>}, body]
          sealed,            \* number of vertices covered by an anchor
          directInvalid,     \* set of directly refined <<v, c>> claim coordinates
          history            \* every (index, record) ever observed sealed — for AppendOnly

vars == <<log, sealed, directInvalid, history>>

Idx == 1..Len(log)
ClaimCoords == {<<v, c>> : v \in Idx, c \in 1..2}
ValidClaimCoords == {coord \in ClaimCoords : coord[2] <= log[coord[1]].claims}

Init == log = << >> /\ sealed = 0 /\ directInvalid = {} /\ history = {}

AppendEpisode(nClaims) ==
  /\ Len(log) < MaxV
  /\ nClaims \in 1..2
  /\ log' = Append(log, [kind |-> "episode", claims |-> nClaims, prem |-> {}, refines |-> <<0, 0>>, body |-> Len(log) + 1])
  /\ UNCHANGED <<sealed, directInvalid, history>>

\* derived: premises are existing <<v, c>> claims (acyclic by construction)
AppendDerived(P) ==
  /\ Len(log) < MaxV
  /\ P /= {} /\ P \subseteq ValidClaimCoords
  /\ log' = Append(log, [kind |-> "derived", claims |-> 1, prem |-> P, refines |-> <<0, 0>>, body |-> Len(log) + 1])
  /\ UNCHANGED <<sealed, directInvalid, history>>

\* refinement: non-destructively supersedes a specific claim <<oldV, oldC>> without deleting oldV
Refine(oldCoord, P) ==
  /\ Len(log) < MaxV
  /\ oldCoord \in ValidClaimCoords
  /\ oldCoord \notin directInvalid
  /\ P /= {} /\ P \subseteq ValidClaimCoords
  /\ log' = Append(log, [kind |-> "refinement", claims |-> 1, prem |-> P, refines |-> oldCoord, body |-> Len(log) + 1])
  /\ directInvalid' = directInvalid \cup {oldCoord}
  /\ UNCHANGED <<sealed, history>>

\* anchor: seal the whole current log (one batch)
Anchor ==
  /\ sealed < Len(log)
  /\ sealed' = Len(log)
  /\ history' = history \cup {<<i, log[i]>> : i \in 1..Len(log)}
  /\ UNCHANGED <<log, directInvalid>>

\* adversary: try to rewrite a vertex
Tamper(i) ==
  /\ i \in Idx /\ (AllowSealedTamper \/ i > sealed)
  /\ log' = [log EXCEPT ![i].body = 0]
  /\ UNCHANGED <<sealed, directInvalid, history>>

Next ==
  \/ \E n \in 1..2 : AppendEpisode(n)
  \/ \E P \in SUBSET ValidClaimCoords : AppendDerived(P)
  \/ \E oc \in ValidClaimCoords, P \in SUBSET ValidClaimCoords : Refine(oc, P)
  \/ Anchor
  \/ \E i \in Idx : Tamper(i)

Spec == Init /\ [][Next]_vars

\* ── invariants ──────────────────────────────────────────────────────────
TypeOK == /\ sealed \in 0..MaxV /\ directInvalid \subseteq ValidClaimCoords /\ Len(log) <= MaxV

Acyclic == \A i \in Idx : \A p \in log[i].prem : p[1] < i

RECURSIVE Reaches(_, _)
Reaches(i, d) == IF log[i].kind = "episode" THEN TRUE
                 ELSE IF d = 0 THEN FALSE
                 ELSE \E p \in log[i].prem : Reaches(p[1], d - 1)
Traceable == \A i \in Idx : Reaches(i, MaxV)

AppendOnly == \A h \in history : h[1] \in Idx /\ log[h[1]] = h[2]

NoDeleteOnRefine == \A oc \in directInvalid : oc[1] \in Idx

RECURSIVE ClaimInvalid(_, _)
ClaimInvalid(coord, d) ==
  IF coord \in directInvalid THEN TRUE
  ELSE IF d = 0 THEN FALSE
  ELSE /\ log[coord[1]].kind = "derived"
       /\ \E p \in log[coord[1]].prem : ClaimInvalid(p, d - 1)

AllInvalidClaims == {c \in ValidClaimCoords : ClaimInvalid(c, MaxV)}
CurrentView == {c \in ValidClaimCoords : c \notin AllInvalidClaims}
ViewSound ==
  /\ CurrentView \cap AllInvalidClaims = {}
  /\ \A c \in CurrentView : c \notin directInvalid
  /\ \A c \in CurrentView : log[c[1]].kind = "derived" => (\A p \in log[c[1]].prem : p \in CurrentView)

Invariants == TypeOK /\ Acyclic /\ Traceable /\ AppendOnly /\ NoDeleteOnRefine /\ ViewSound
=============================================================================
