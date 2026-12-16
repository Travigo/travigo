#!/bin/sh
# Run from this directory via go generate.
set -eu
${MSGP_GENERATOR:-go run github.com/tinylib/msgp@v1.6.4} -file dto.go -o dto_gen.go -tests=false -io=false
# The default generated decoder trusts array/map count when allocating.
# Insert an allocation guard where generated code requests a fresh collection.
python3 - <<'PY'
import pathlib,re
p=pathlib.Path("dto_gen.go")
s=p.read_text()
pat=r'(?m)^([ \t]*)(z\.\w+(?:\[[^\n\]]+\])? = make\((?:\[\]|map\[)[^,\n]+, (zb[0-9]+)\))$'
s,count=re.subn(pat,r'\1if !collectionFits(\3, bts) { return nil, msgp.ErrShortBytes }\n\1\2',s)
allocs=len(re.findall(r'make\((?:\[\]|map\[)[^,\n]+, zb[0-9]+\)',s))
if not count or count!=allocs:
 raise SystemExit(f"generator allocation guard mismatch: {count} vs {allocs}")
pat_encode=r'(?m)^([ \t]*)(o = msgp.Append(?:Array|Map)Header\(o, uint32\(len\((z\.[^\n]+?)\)\)\))$'
s,encodes=re.subn(pat_encode,r'\1if len(\3) > maxCollectionEntries { return nil, msgp.ErrShortBytes }\n\1\2',s)
if encodes!=allocs:
 raise SystemExit(f"generator encode collection guard mismatch: {encodes} vs {allocs}")
p.write_text(s)
PY
gofmt -w dto_gen.go
