"""Reconstruct a Nektar tree and verify all Git blob IDs before publishing the local directory."""
import argparse
from functools import lru_cache
import hashlib
from itertools import accumulate
import json
from pathlib import Path
from tempfile import TemporaryDirectory
from zipfile import ZipFile

def rebuild(archive, target, optimized):
    if target.exists():
        raise FileExistsError(target)
    with ZipFile(archive) as z:
        def read(name):
            return json.loads(z.read(name + ".json"))
        manifest = read("manifest")
        rows = read("terms")
        offsets = list(accumulate(read("sizes"), initial=0))
        data = z.read("bytes.bin")
    if len(data) != offsets[-1]:
        raise ValueError("Invalid byte pool length")

    @lru_cache(maxsize=16384)
    def render(ref):
        if ref < 0:
            index = ~ref
            return data[offsets[index]:offsets[index+1]]
        return b"".join(map(render, rows[ref][2]))

    with TemporaryDirectory(dir=target.parent) as tmp:
        root = Path(tmp)/"tree"
        root.mkdir()
        for path, original in manifest["files"].items():
            item = Path(path)
            if item.is_absolute() or ".." in item.parts or original["mode"] not in ("100644", "100755"):
                raise ValueError(path)
            entry = manifest["optimized"].get(path, original) if optimized else original
            raw = b"".join(map(render, entry["terms"]))
            oid = hashlib.sha1(b"blob " + str(len(raw)).encode() + b"\0" + raw).hexdigest()
            if oid != entry["oid"]:
                raise ValueError("Incorrect file content: " + path)
            out = root/item
            out.parent.mkdir(parents=True, exist_ok=True)
            out.write_bytes(raw)
            out.chmod(int(original["mode"], 8) & 0o777)
        root.rename(target)
    print(f"{len(manifest['files'])} files verified in {target}")

if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path)
    parser.add_argument("target", type=Path)
    parser.add_argument("--optimized", action="store_true")
    args = parser.parse_args()
    rebuild(args.archive, args.target, args.optimized)
