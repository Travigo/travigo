"""Protect msgp's generated cache readers from untrusted collection lengths."""
import pathlib
import re
import sys

p = pathlib.Path(sys.argv[1])
s = p.read_text()
array = r"(?m)^(\s*)if cap\((z\.\w+)\) >= int\((zb\d+)\) \{\s*\2 = \(\2\)\[:\3\]\s*\} else \{\s*\2 = make\((\[\][^,\n]+), \3\)\s*\}\s*for (za\d+) := range \2 \{"
def guard_array(m):
    i, dest, n, typ, ix = m.groups()
    # Preserve slice reuse and the common single allocation for real feeds.
    return f"""{i}if uint64({n}) > uint64(len(bts)) {{ return nil, msgp.ErrShortBytes }}
{i}if cap({dest}) >= int({n}) {{
{i}    {dest} = {dest}[:{n}]
{i}}} else {{
{i}    {dest} = make({typ}, min({n}, maxInitialItems))
{i}}}
{i}for {ix} := 0; {ix} < int({n}); {ix}++ {{
{i}    if {ix} == len({dest}) {{ var zero {typ[2:]}; {dest} = append({dest}, zero) }}"""
expected = len(re.findall(r"make\((?:\[\]|map\[)[^,\n]+, zb\d+\)", s))
s, arrays = re.subn(array, guard_array, s)
maps = r"(?m)^([ \t]*)(z\.\w+ = make\(map\[[^,\n]+), (zb\d+)\)$"
s, nmap = re.subn(maps,r"\1if uint64(\3)*2 > uint64(len(bts)) { return nil, msgp.ErrShortBytes }\n\1\2, min(\3, maxInitialItems))",s)
if not expected or expected != arrays + nmap:
    sys.exit(f"unguarded cache collection: {expected} allocations, {arrays} slices and {nmap} maps")
# A valid Redis value cannot contain more than 512 MiB elements; guard uint32 conversions on encode.
pattern = r"(?m)^([ \t]*)(o = msgp.Append(?:Array|Map)Header\(o, uint32\(len\((z\.[^\n]+?)\)\)\))$"
s, encodes = re.subn(pattern,r"\1if len(\3) > 512<<20 { return nil, msgp.ErrShortBytes }\n\1\2",s)
if encodes != expected:
    sys.exit("unexpected cache collection encoder")
p.write_text(s)
