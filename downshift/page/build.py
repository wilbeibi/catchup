#!/usr/bin/env python3
"""Turn the job store into the page's data. usage: build.py <policy-key> <out.json>"""
import glob, json, os, sys
S = os.environ["DOWNSHIFT_STORE"]
key, out = sys.argv[1], sys.argv[2]
def rd(j, label):
    try: return json.load(open(f"{S}/results/{j}/{label}.json"))
    except FileNotFoundError: return None
rows = []
for p in sorted(glob.glob(f"{S}/jobs/*/job.json")):
    j = json.load(open(p))
    if not j.get("request") or j.get("source") == "unfair": continue
    top = []
    for r in "123":
        a, v = rd(j["id"], f"solve-opus-{r}"), rd(j["id"], f"solve-opus-{r}.judge")
        if a and v: top.append([round(a["cost"], 4), v["right"]])
    mid = [(rd(j["id"], "solve-sonnet-1") or {}).get("cost"), (rd(j["id"], "solve-sonnet-1.judge") or {}).get("right")]
    t = rd(j["id"], f"trial-{key}-1")
    if not t: continue
    a, v = rd(j["id"], "solve-haiku-1"), rd(j["id"], "solve-haiku-1.judge")
    patch = t["patch"]
    rows.append(dict(id=j["id"], repo=j["repo"], commit=j["commit"][:7], date=j["date"], title=j["title"], set=j.get("set", ""),
        lines=j["lines"], request=j["request"], right=t["right"], by=t["by"], cost=round(t["cost"], 4), top=top,
        mid=mid if mid[0] is not None else None, bare=[round(a["cost"], 4), v["right"]] if a and v else None,
        steps=[[s["what"], s.get("model", "").replace("claude-", ""), s["result"], round(s["cost"], 4), round(s.get("seconds", 0))] for s in t["steps"]],
        tests=len(j["new"]), patch=patch[:14000] + ("\n[cut here for the page]" if len(patch) > 14000 else "")))
rows.sort(key=lambda r: r["date"])
with open(out, "w") as f:
    f.write("[\n" + ",\n".join(json.dumps(r, ensure_ascii=False) for r in rows) + "\n]\n")
print(len(rows), "jobs", os.path.getsize(out) // 1024, "KB")
