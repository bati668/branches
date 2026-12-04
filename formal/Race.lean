import Lean

namespace Race

inductive Event where
  | reject | pass (candidate : Nat) | failure
  deriving Repr

inductive Gate where
  | ready | winner (candidate : Nat) | stopped
  deriving Repr, DecidableEq

/-- The second component grants authority to the caller that sealed the gate. -/
def step : Gate → Event → Gate × Bool
  | .ready, .pass n => (.winner n, true)
  | .ready, .failure => (.stopped, true)
  | gate, _ => (gate, false)

def run (g : Gate) : List Event → Gate
  | [] => g
  | event :: rest => run (step g event).1 rest

theorem winner_persists (n : Nat) (events : List Event) :
    run (.winner n) events = .winner n := by
  induction events with
  | nil => rfl
  | cons _ _ ih => exact ih

theorem failure_persists (events : List Event) : run .stopped events = .stopped := by
  induction events with
  | nil => rfl
  | cons _ _ ih => exact ih

theorem grant_requires_pass (g : Gate) (e : Event) (n : Nat)
    (h : step g e = (.winner n, true)) : g = .ready ∧ e = .pass n := by
  cases g <;> cases e <;> simp_all [step]

def grants (g : Gate) : List Event → Nat
  | [] => 0
  | event :: rest => (if (step g event).2 then 1 else 0) + grants (step g event).1 rest

theorem sealed_grants_zero (events : List Event) (g : Gate) (hg : g ≠ .ready) :
    grants g events = 0 := by
  induction events with
  | nil => rfl
  | cons e es ih => cases g <;> simp_all [grants, step]

theorem at_most_one_grant (events : List Event) (g : Gate) : grants g events ≤ 1 := by
  induction events generalizing g with
  | nil => simp [grants]
  | cons e es ih =>
    cases g <;> cases e <;> simp [grants, step, sealed_grants_zero, ih]

def code : Gate → Int
  | .ready => 0
  | .stopped => -1
  | .winner n => Int.ofNat (n+1)

def events : List (Int × Event) := [(0, .reject), (1, .pass 0), (2, .pass 1), (-1, .failure)]

end Race

open Race

def main : IO Unit := do
  for a in events do
    for b in events do
      for c in events do
        for d in events do
          let mut gate := Gate.ready
          let mut transitions := #[]
          for (input, event) in [a,b,c,d] do
            let (next, granted) := step gate event
            transitions := transitions.push s!"{input},{code next},{if granted then 1 else 0}"
            gate := next
          IO.println (String.intercalate " " transitions.toList)
