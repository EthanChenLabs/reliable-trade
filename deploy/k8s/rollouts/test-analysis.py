"""Exercise the query shipped in the AnalysisTemplate with promtool."""

import json
from pathlib import Path
import subprocess
import sys
import tempfile
import textwrap


template = Path(__file__).with_name("analysis.yaml").read_text(encoding="utf-8")
query = textwrap.dedent(template.split("          query: |\n", 1)[1])
query = query.replace("{{args.canary-hash}}", "candidate").replace("{{args.stable-hash}}", "stable")

normal = {
    ("http_5xx_ratio", "candidate"): "0+0x12",
    ("http_p99", "candidate"): "0.035+0x12",
    ("order_success_ratio", "candidate"): "0.999+0x12",
    ("http_p99", "stable"): "0.025+0x12",
    ("order_success_ratio", "stable"): "1+0x12",
}
scenarios = [
    ("healthy", {}, 1),
    ("5xx", {("http_5xx_ratio", "candidate"): "0.011+0x12"}, 2),
    ("slow", {("http_p99", "candidate"): "0.051+0x12"}, 2),
    ("order regression", {("order_success_ratio", "candidate"): "0.989+0x12"}, 2),
    ("below p99 floor", {("http_p99", "stable"): "0.015+0x12"}, 1),
    ("insufficient orders", {("order_success_ratio", "candidate"): None}, 0),
    ("missing stable signal", {("http_p99", "stable"): None}, 0),
    ("invalid histogram", {("http_p99", "candidate"): " ".join(["NaN"] * 13)}, 0),
    ("stable series ended after 100%", {
        ("http_p99", "stable"): "0.025 stale",
        ("order_success_ratio", "stable"): "1 stale",
    }, 1),
]

tests = []
for name, overrides, result in scenarios:
    series = normal | overrides
    tests.append({
        "name": name,
        "input_series": [
            {"series": f'rollout:trade_{metric}:5m{{rollouts_pod_template_hash="{revision}"}}', "values": values}
            for (metric, revision), values in series.items() if values is not None
        ],
        "promql_expr_test": [{
            "expr": query,
            "eval_time": "6m",
            "exp_samples": [{"labels": "{}", "value": result}],
        }],
    })

with tempfile.TemporaryDirectory() as directory:
    fixture = Path(directory) / "analysis-test.json"
    fixture.write_text(json.dumps({"evaluation_interval": "30s", "tests": tests}), encoding="utf-8")
    subprocess.run([sys.argv[1], "test", "rules", str(fixture)], check=True)
