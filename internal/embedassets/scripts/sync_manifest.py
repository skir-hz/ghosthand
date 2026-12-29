import hashlib, json, os, stat, sys
root = sys.argv[2]
raw_in = sys.stdin.read().strip()
expected = json.loads(raw_in) if raw_in else None
files = {}
dirs = []
def _raise_err(err):
    raise err
for cur, dirnames, filenames in os.walk(root, topdown=True, followlinks=False, onerror=_raise_err):
    rel_cur = os.path.relpath(cur, root)
    rel_cur = "" if rel_cur == "." else rel_cur.replace(os.sep, "/")
    keep_dirs = []
    for d in dirnames:
        full = os.path.join(cur, d)
        rel = f"{rel_cur}/{d}" if rel_cur else d
        st = os.lstat(full)
        if stat.S_ISLNK(st.st_mode):
            files[rel] = {"type": "symlink", "size": st.st_size, "sha256": None}
        else:
            dirs.append(rel)
            keep_dirs.append(d)
    dirnames[:] = keep_dirs
    for fn in filenames:
        full = os.path.join(cur, fn)
        rel = f"{rel_cur}/{fn}" if rel_cur else fn
        st = os.lstat(full)
        if stat.S_ISLNK(st.st_mode):
            files[rel] = {"type": "symlink", "size": st.st_size, "sha256": None}
        elif stat.S_ISREG(st.st_mode):
            digest = None
            if expected is None or expected.get(rel) == st.st_size:
                h = hashlib.sha256()
                with open(full, "rb") as fh:
                    while True:
                        chunk = fh.read(262144)
                        if not chunk:
                            break
                        h.update(chunk)
                digest = h.hexdigest()
            files[rel] = {"type": "file", "size": st.st_size, "sha256": digest}
        else:
            files[rel] = {"type": "other", "size": st.st_size, "sha256": None}
print(json.dumps({"files": files, "dirs": dirs}, ensure_ascii=True))