"""Build a reproducible public upload from a small allowlist of files."""
import argparse
import json
from pathlib import Path
import struct
from urllib.parse import urlsplit
from zipfile import ZipFile, ZipInfo, ZIP_DEFLATED

source = Path(__file__).resolve().parents[1] / "plugins/travigo"
files = ("plugin.json", "mcp.json", "assets/travigo.png")


def require(ok, message):
    if not ok:
        raise ValueError(message)


def https(value):
    u = urlsplit(value)
    return u.scheme == "https" and u.hostname and not u.username and not u.password and len(value) <= 1024


def validate(z):
    require(z.namelist() == list(files) and z.testzip() is None, "Unexpected archive contents")
    p = json.loads(z.read("plugin.json"))
    m = json.loads(z.read("mcp.json"))
    for doc, kind in [(p, "plugin"), (m, "mcp")]:
        require(doc["$schema"] == f"https://agent-plugins.org/schemas/1.0.0/{kind}.schema.json", kind)
    o = p["extensions"]["com.openai"]
    require(p["name"] == "travigo" and "apps" not in p and "apps" not in o, "Invalid identity or private binding")
    i = o["interface"]
    for field, limit in [("displayName", 30), ("shortDescription", 30), ("longDescription", 4000), ("developerName", 80)]:
        require(i[field].strip() and len(i[field]) <= limit, field)
    require(i["category"] == "Travel", "category")
    prompts = i["defaultPrompt"]
    require(0 < len(prompts) <= 3 and len(set(prompts)) == len(prompts), "prompt count")
    for prompt in prompts:
        require(prompt.strip() and len(prompt) <= 128 and "\n" not in prompt and "@" not in prompt, "prompt")
    for field in ["websiteURL", "supportURL", "privacyPolicyURL", "termsOfServiceURL"]:
        require(https(i[field]), field)
    for field in ["logo", "composerIcon"]:
        data = z.read(str(Path(i[field])))
        require(data.startswith(b"\x89PNG\r\n\x1a\n") and len(data) <= 5*1024*1024, field)
        w, h = struct.unpack(">II", data[16:24])
        require(256 <= w == h <= 4096, "icon dimensions")
    require(list(m["mcpServers"]) == ["travigo"], "MCP server count")
    server = m["mcpServers"]["travigo"]
    require(server["type"] == "streamable-http" and server["url"] == "https://mcp.travigo.app", "server")
    auth = server["extensions"]["com.openai"]["auth"]
    require(auth["type"] == "oauth" and https(auth["authorizationUrl"]) and https(auth["tokenUrl"]), "OAuth endpoints")
    c = auth["client"]
    require(c["mode"] == "provided" and c["clientId"] and c["tokenEndpointAuthMethod"] == "none", "public client")
    require("transport:read" in auth["baseScopes"] and "clientSecret" not in auth and "clientSecret" not in c, "OAuth")
    review = o["review"]
    require(review["commerce"] is False and o["publication"]["countries"] == [] and o["publication"]["release_notes"], "publication")
    for kind, count in [("positive", 5), ("negative", 3)]:
        cases = review["test_cases"][kind]
        require(len(cases) == count, kind)
        for case in cases:
            require(case["description"].strip() and case["prompt"].strip(), kind)
            if kind == "positive":
                require(case["tools_triggered"].strip() and case["expected_behavior"].strip(), kind)
    demo = review.get("demo_recording_url")
    if demo:
        require(https(demo), "demo URL")
    return demo


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path)
    parser.add_argument("--require-demo", action="store_true")
    args = parser.parse_args()
    args.output.parent.mkdir(parents=True, exist_ok=True)
    with ZipFile(args.output, "w") as archive:
        for name in files:
            path = source / name
            require(path.resolve().is_relative_to(source) and not path.is_symlink(), name)
            archive.writestr(ZipInfo(name), path.read_bytes(), compress_type=ZIP_DEFLATED)
    with ZipFile(args.output) as archive:
        demo = validate(archive)
    if not demo:
        print("Draft only. The reviewer walkthrough URL is missing.")
        require(not args.require_demo, "Missing demo")
    print(f"Checked {args.output}")
