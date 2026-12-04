import Lean

namespace Memory

def accepts (savedMiB observedBytes : Int) : Bool :=
  0 < savedMiB && savedMiB * 1048576 ≤ 9223372036854775807 &&
  savedMiB * 1048576 == observedBytes

theorem accepted_bytes_match {m b : Int} (h : accepts m b = true) :
    m * 1048576 = b := by
  simp [accepts] at h
  exact h.2

theorem distinct_sizes_cannot_accept_same_guest {m n b : Int}
    (hm : accepts m b = true) (hn : accepts n b = true) : m = n := by
  have h₁ := accepted_bytes_match hm
  have h₂ := accepted_bytes_match hn
  omega

end Memory

def main : IO Unit := do
  for m in ([-1, 0, 1, 192, 1024, 8796093022207, 8796093022208] : List Int) do
    for b in ([-1, 0, 1, 1048576, 201326592, 1073741824, 1073741825, 9223372036853727232] : List Int) do
      IO.println s!"{m} {b} {Memory.accepts m b}"
