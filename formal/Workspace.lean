import Lean

namespace Workspace

inductive Entry where | missing | dir | file | link
  deriving DecidableEq, Repr

def directoryOK (old : Entry) : Bool := old == .missing || old == .dir

def admit (parents : List Entry) (old next : Entry) : Bool :=
  parents.all directoryOK && next != .missing &&
    (old == .missing || (old == .dir && next == .dir))

theorem ancestors_are_directories (ps : List Entry) (old new p : Entry)
    (ok : admit ps old new = true) (member : p ∈ ps) : p = .missing ∨ p = .dir := by
  simp [admit, List.all_eq_true] at ok
  simpa [directoryOK] using ok.1.1 p member

theorem existing_entry_is_only_reused_as_directory (ps : List Entry) (old new : Entry)
    (ok : admit ps old new = true) (present : old ≠ .missing) : old = .dir ∧ new = .dir := by
  have leaf := (Bool.and_eq_true_iff.mp ok).2
  simpa [present] using leaf

end Workspace

open Workspace
def main : IO Unit := do
  let entries := [Entry.missing, .dir, .file, .link]
  for a in entries do
    for b in entries do
      for old in entries do
        for next in [Entry.dir, .file, .link] do
          IO.println s!"{repr a}\t{repr b}\t{repr old}\t{repr next}\t{admit [a,b] old next}"
