import Lean

namespace Session

inductive State where | empty | active | publish | discard
  deriving DecidableEq, Repr
inductive Event where | ok | fail | commit | abort
  deriving DecidableEq, Repr

def step : State → Event → State
  | .publish, _ => .publish
  | .discard, _ => .discard
  | _, .ok => .active
  | .active, .commit => .publish
  | _, _ => .discard

def run (s : State) (events : List Event) := events.foldl step s

theorem empty_commit_discards : step .empty .commit = .discard := rfl

theorem discard_is_final (events : List Event) : run .discard events = .discard := by
  induction events with
  | nil => rfl
  | cons e es ih => cases e <;> exact ih

theorem publish_is_final (events : List Event) : run .publish events = .publish := by
  induction events with
  | nil => rfl
  | cons e es ih => cases e <;> exact ih

theorem failing_command_discards (events : List Event) :
    run .active (.fail :: events) = .discard := discard_is_final events

theorem abort_discards (events : List Event) :
    run .active (.abort :: events) = .discard := discard_is_final events

theorem successes_stay_private (n : Nat) :
    run .active (List.replicate n .ok) = .active := by
  induction n with
  | zero => rfl
  | succ n ih => simpa [run, List.replicate, step] using ih

theorem publish_requires_commit (s : State) (e : Event)
    (openState : s = .empty ∨ s = .active) :
    step s e = .publish ↔ s = .active ∧ e = .commit := by
  rcases openState with rfl | rfl <;> cases e <;> decide

end Session

open Session
def stateName : State → String
  | .empty => "empty" | .active => "active" | .publish => "publish" | .discard => "discard"
def eventName : Event → String
  | .ok => "ok" | .fail => "fail" | .commit => "commit" | .abort => "abort"
def main : IO Unit := do
  for s in [State.empty, .active, .publish, .discard] do
    for e in [Event.ok, .fail, .commit, .abort] do
      IO.println s!"{stateName s}\t{eventName e}\t{stateName (step s e)}"
