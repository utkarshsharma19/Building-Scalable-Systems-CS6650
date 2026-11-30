#!/usr/bin/env python3
"""Screenshots/evidence of the AWS run.

- CloudWatch graph PNGs (rendered by CloudWatch itself via GetMetricWidgetImage): ECS CPU and memory per node.
- Images of the ECS service list, Cloud Map DNS records and node start-up logs (from the AWS CLI).

usage: .venv/bin/python scripts/aws_evidence.py START_ISO END_ISO [profile] [region] [LF_END_ISO] [LL_START_ISO]
"""
import base64
import json
import pathlib
import subprocess
import sys

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt  # noqa: E402

ROOT = pathlib.Path(__file__).resolve().parent.parent
OUT = ROOT / "screenshots"
OUT.mkdir(exist_ok=True)
START, END = sys.argv[1], sys.argv[2]
PROFILE = sys.argv[3] if len(sys.argv) > 3 else "hw8"
REGION = sys.argv[4] if len(sys.argv) > 4 else "us-west-2"
CLUSTER = "hw10-cluster"
# optional: end of the Leader-Follower runs / start of the Leaderless runs, to crop each CPU graph
LF_END = sys.argv[5] if len(sys.argv) > 5 else None
LL_START = sys.argv[6] if len(sys.argv) > 6 else None
LF = ["lf-leader", "lf-follower1", "lf-follower2", "lf-follower3", "lf-follower4"]
LL = ["ll-node0", "ll-node1", "ll-node2", "ll-node3", "ll-node4"]
COLORS = ["#257de0", "#f47230", "#00b894", "#f2a600", "#ee7fac"]


def aws(*args):
    out = subprocess.run(["aws", *args, "--profile", PROFILE, "--region", REGION, "--output", "json"],
                         check=True, capture_output=True, text=True).stdout
    return json.loads(out) if out.strip() else {}


def widget(name, title, metric, services, stat="Average", start=None, end=None):
    w = {
        "title": title, "view": "timeSeries", "stacked": False, "region": REGION, "period": 60, "stat": stat,
        "start": start or START, "end": end or END, "width": 1200, "height": 460,
        "yAxis": {"left": {"min": 0, "label": "%", "showUnits": False}},
        "metrics": [["AWS/ECS", metric, "ClusterName", CLUSTER, "ServiceName", s, {"color": c, "label": s}]
                    for s, c in zip(services, COLORS)],
    }
    res = aws("cloudwatch", "get-metric-widget-image", "--metric-widget", json.dumps(w))
    (OUT / f"{name}.png").write_bytes(base64.b64decode(res["MetricWidgetImage"]))
    print("wrote", name)


def text_image(name, title, lines):
    h = 0.7 + 0.24 * len(lines)
    fig = plt.figure(figsize=(12, h))
    fig.patch.set_facecolor("#1e1e1e")
    fig.text(0.012, 1 - 0.25 / h, title, color="#9cdcfe", family="Menlo", fontsize=11, va="top")
    for i, line in enumerate(lines):
        fig.text(0.012, 1 - (0.65 + 0.24 * i) / h, line, color="#f0f0f0", family="Menlo", fontsize=10, va="top")
    fig.savefig(OUT / f"{name}.png", dpi=220, facecolor=fig.get_facecolor())
    plt.close(fig)
    print("wrote", name)


def main():
    widget("aws-cpu-leader-follower", "ECS CPU % per node - Leader-Follower (its 12 load-test runs)", "CPUUtilization", LF, end=LF_END)
    widget("aws-cpu-leaderless", "ECS CPU % per node - Leaderless (its 4 load-test runs)", "CPUUtilization", LL, start=LL_START)
    widget("aws-cpu-max-leader-follower", "ECS CPU % per node, 1-minute MAXIMUM - Leader-Follower", "CPUUtilization", LF, "Maximum")
    widget("aws-memory", "ECS memory % per node (all 10 nodes)", "MemoryUtilization", LF + LL)

    svc = aws("ecs", "describe-services", "--cluster", CLUSTER, "--services", *(LF + LL))["services"]
    lines = [f"{'SERVICE':<15}{'STATUS':<9}{'DESIRED':>8}{'RUNNING':>8}  {'LAUNCH':<8}{'TASK DEF':<26}DISCOVERY"]
    for s in svc:
        reg = "cloud map" if s.get("serviceRegistries") else "-"
        lines.append(f"{s['serviceName']:<15}{s['status']:<9}{s['desiredCount']:>8}{s['runningCount']:>8}  "
                     f"{s.get('launchType', ''):<8}{s['taskDefinition'].split('/')[-1]:<26}{reg}")
    text_image("aws-ecs-services", f"$ aws ecs describe-services --cluster {CLUSTER}   (us-west-2, Fargate ARM64, 0.25 vCPU / 512 MB each)", lines)

    ns = [n for n in aws("servicediscovery", "list-namespaces")["Namespaces"] if n["Name"] == "hw10.local"][0]
    lines = [f"{'DNS NAME':<26}{'PRIVATE IP':<16}INSTANCE"]
    for s in aws("servicediscovery", "list-services", "--filters", f"Name=NAMESPACE_ID,Values={ns['Id']}")["Services"]:
        for inst in aws("servicediscovery", "list-instances", "--service-id", s["Id"])["Instances"]:
            lines.append(f"{s['Name'] + '.hw10.local':<26}{inst['Attributes'].get('AWS_INSTANCE_IPV4', ''):<16}{inst['Id'][:12]}")
    lines[1:] = sorted(lines[1:])
    text_image("aws-cloudmap", "$ aws servicediscovery list-instances   (namespace hw10.local - how nodes find each other)", lines)

    logs = subprocess.run(["aws", "logs", "filter-log-events", "--log-group-name", "/ecs/hw10-kvnode", "--filter-pattern", "kvnode mode",
                           "--profile", PROFILE, "--region", REGION, "--output", "json"], capture_output=True, text=True, check=True)
    seen, lines = set(), []
    for e in json.loads(logs.stdout)["events"]:
        node = e["logStreamName"].split("/")[0]
        if node in seen:
            continue
        seen.add(node)
        msg = e["message"].split("kvnode ", 1)[1].replace("http://", "").replace(".hw10.local:8080", "")
        lines.append(f"{node:<13} {msg[:112]}")
    lines.sort()
    text_image("aws-node-logs", "CloudWatch Logs /ecs/hw10-kvnode - start-up line of every node (PEERS = Cloud Map names)", lines)


if __name__ == "__main__":
    main()
