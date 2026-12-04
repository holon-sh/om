#!/usr/bin/env python3
"""Audits each run's transcript: skills invoked, skill files opened, leaks, cost. Usage: audit.py <run id>. Writes runs/<id>/audit.json."""
import json, re, sys

S = "/tmp/claude-0/s/685888657647/scratchpad/eval"
LEAK = re.compile(r"/home/user/om|proxy\.golang\.org|holon-sh/om@|github\.com/holon-sh/om/(pull|commit)|/mnt/user-data|\.claude/plugins")


def main(run):
    out = f"{S}/runs/{run}"
    skills_invoked, skill_files_read, leaks, tools = [], set(), [], {}
    init_skills, result = None, {}
    for line in open(f"{out}/transcript.jsonl"):
        try:
            d = json.loads(line)
        except ValueError:
            continue
        if d.get("type") == "system" and d.get("subtype") == "init":
            init_skills = d.get("skills")
        if d.get("type") == "result":
            result = d
        if d.get("type") != "assistant":
            continue
        for block in d.get("message", {}).get("content", []):
            if block.get("type") != "tool_use":
                continue
            name, inp = block["name"], block.get("input", {})
            tools[name] = tools.get(name, 0) + 1
            text = json.dumps(inp)
            if name == "Skill":
                skills_invoked.append(inp.get("skill"))
            for m in re.findall(r"\.claude/skills/([^/\"\s]+)/([^\"\s]*)", text):
                skill_files_read.add("/".join(m))
            if name in ("WebFetch", "WebSearch") or LEAK.search(text):
                leaks.append(f"{name}: {text[:200]}")
    audit = dict(run=run, skills_listed=init_skills, skills_invoked=skills_invoked,
                 skill_files_touched=sorted(skill_files_read), leaks=leaks, tools=tools,
                 turns=result.get("num_turns"), cost_usd=result.get("total_cost_usd"),
                 duration_s=round((result.get("duration_ms") or 0) / 1000), is_error=result.get("is_error"),
                 final_message=(result.get("result") or "")[:3000])
    json.dump(audit, open(f"{out}/audit.json", "w"), indent=1)
    print(run, "invoked", skills_invoked, "files", len(skill_files_read), "leaks", len(leaks), "cost", audit["cost_usd"])


if __name__ == "__main__":
    main(sys.argv[1])
