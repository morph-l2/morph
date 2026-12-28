import Bridge.Replay

open Morph.Bridge.Replay

def main (argv : List String) : IO Unit := do
  let [file] := argv | throw (IO.userError "expected one native trace file")
  let h ← IO.FS.Handle.mk file .read
  let cases ← IO.ofExcept (Lean.Json.parse (← h.getLine) >>= Lean.fromJson?)
  IO.ofExcept (probes cases)
  let mut count := 0
  let mut blocks := 0
  repeat
    let line ← h.getLine
    if line.isEmpty then break
    let j ← IO.ofExcept (Lean.Json.parse line)
    let name ← IO.ofExcept (j.getObjValAs? String "name")
    let (vector, n) ← IO.ofExcept ((batch j).mapError (fun e => s!"{name} failed {e}"))
    IO.println vector
    blocks := blocks + n
    count := count + 1
  if count == 0 then throw (IO.userError "no mainnet fixtures")
  IO.eprintln s!"Matched {count} mainnet batches, {blocks} blocks and {cases.length} fork probes"
