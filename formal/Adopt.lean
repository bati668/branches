import Lean

namespace Branches

/-- Branch identities never repeat in a store. Images denote immutable VM checkpoints. -/
structure Receipt where
  id : Nat
  revision : Nat
  image : Nat
  deriving DecidableEq, Repr

structure Head where
  current : Receipt
  base : Option Receipt
  deriving DecidableEq, Repr

def Eligible (target child : Head) (review : Receipt) : Prop :=
  review = child.current ∧ child.base = some target.current ∧
  child.current.revision ≠ 0 ∧ child.current.id ≠ target.current.id

instance (t c : Head) (r : Receipt) : Decidable (Eligible t c r) :=
  by unfold Eligible; infer_instance

def advance (t c : Head) : Head :=
  {t with current := {t.current with revision := t.current.revision + 1, image := c.current.image}}

def adopt (t c : Head) (r : Receipt) : Option Head :=
  if Eligible t c r then some (advance t c) else none

theorem success_iff (t c : Head) (r : Receipt) (next : Head) :
    adopt t c r = some next ↔ Eligible t c r ∧ next = advance t c := by
  by_cases h : Eligible t c r <;> simp [adopt, h, eq_comm]

theorem selected_image (t c next : Head) (r : Receipt) (h : adopt t c r = some next) :
    next.current.image = r.image := by
  obtain ⟨⟨hr, _⟩, hn⟩ := (success_iff t c r next).1 h
  simp [hn, hr, advance]

theorem stale_review (t c : Head) (r : Receipt) (h : r ≠ c.current) :
    adopt t c r = none := by simp [adopt, Eligible, h]

theorem stale_parent (t c : Head) (r : Receipt) (h : c.base ≠ some t.current) :
    adopt t c r = none := by simp [adopt, Eligible, h]

theorem one_winner (t a b next : Head) (ra rb : Receipt)
    (ha : adopt t a ra = some next) (hb : b.base = some t.current) :
    adopt next b rb = none := by
  obtain ⟨_, hn⟩ := (success_iff t a ra next).1 ha
  apply stale_parent
  rw [hb, hn]
  intro h
  have hrev := congrArg Receipt.revision (Option.some.inj h)
  change t.current.revision = t.current.revision + 1 at hrev
  omega

/-- Effect on a table keyed by a stable branch identity, including rejected transitions. -/
def applyResult (table : Nat → Option Head) (key : Nat) (result : Option Head) : Nat → Option Head :=
  match result with
  | none => table
  | some next => fun k => if k = key then some next else table k

theorem rejection_preserves_table (table : Nat → Option Head) (key : Nat) :
    applyResult table key none = table := rfl

theorem other_heads_unchanged (table : Nat → Option Head) (key other : Nat) (r : Option Head)
    (hne : other ≠ key) : applyResult table key r other = table other := by
  cases r <;> simp [applyResult, hne]

end Branches

-- Emit reference cases for the SQLite differential test. The proofs above quantify over all heads.
open Branches

def ticketText (r : Receipt) := s!"{r.id}:{r.revision}:{r.image}.qcow2"

def main : IO Unit := do
  let t : Head := ⟨⟨1, 2, 10⟩, none⟩
  for cid in [1, 2] do
    for rev in [0, 1, 2] do
      for image in [10, 20] do
        let curr : Receipt := ⟨cid, rev, image⟩
        for base in [none, some t.current, some ⟨3, 2, 10⟩, some ⟨1, 1, 10⟩, some ⟨1, 2, 11⟩] do
          let c : Head := ⟨curr, base⟩
          for review in [curr, ⟨3, rev, image⟩, ⟨cid, rev+1, image⟩, ⟨cid, rev, 99⟩] do
            -- In a real table two reads of the same id return the same row.
            if cid != 1 || c == t then
              let result := ((adopt t c review).map (fun h => ticketText h.current)).getD "-"
              IO.println s!"{cid}\t{rev}\t{image}\t{(base.map ticketText).getD "-"}\t{ticketText review}\t{result}"
