import Lean

namespace WorkspaceExport

/-- The terminal guest response is bound to the command token. Matching digests
    are an input to this protocol model; it does not model SHA-256 internally. -/
structure Transfer where
  began : Bool
  bytes : Nat
  exitedOK : Bool
  digestMatches : Bool

def accepted (t : Transfer) : Bool :=
  t.began && (0 < t.bytes) && t.exitedOK && t.digestMatches

theorem success_requires_verified_transfer (t : Transfer) (h : accepted t = true) :
    t.began = true ∧ 0 < t.bytes ∧ t.exitedOK = true ∧ t.digestMatches = true := by
  simpa [accepted, and_assoc] using h

/-- An occupied destination is immutable for the duration of concurrent
    exports. publish models a same-directory, no-replace filesystem link. -/
def publish (dest : Option String) (t : Transfer) (digest : String) : Option String :=
  if dest.isNone && accepted t then some digest else dest

theorem failure_leaves_destination (dest : Option String) (t : Transfer) (d : String)
    (h : accepted t = false) : publish dest t d = dest := by simp [publish, h]

theorem first_publication_wins (t u : Transfer) (a b : String) (h : accepted t = true) :
    publish (publish none t a) u b = some a := by simp [publish, h]

end WorkspaceExport

open WorkspaceExport

def main : IO Unit := do
  for began in [false,true] do
    for bytes in [0,3,6] do
      for exitedOK in [false,true] do
        for digestMatches in [false,true] do
          for occupied in [false,true] do
            let t : Transfer := ⟨began, bytes, exitedOK, digestMatches⟩
            let dest := if occupied then some "previous" else none
            let next := (publish dest t "new").getD "absent"
            IO.println s!"{began} {bytes} {exitedOK} {digestMatches} {occupied} {next}"
