#!/usr/bin/env python3
"""REPORT.md -> HW10-Utkarsh-Sharma.pdf (Markdown -> HTML -> headless Chrome).

usage: .venv/bin/python scripts/build_report.py
"""
import pathlib
import subprocess

import markdown

ROOT = pathlib.Path(__file__).resolve().parent.parent
CHROME = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
CSS = """
@page { size: Letter; margin: 0.6in; }
body { font-family: "Helvetica Neue", Helvetica, Arial, sans-serif; font-size: 9.8pt; line-height: 1.45; color: #111; }
h1 { font-size: 19pt; margin: 0 0 4pt; }
h2 { font-size: 13pt; background: #f1f1f1; border-left: 3px solid #333; padding: 5pt 9pt; margin: 18pt 0 9pt; page-break-after: avoid; }
h3 { font-size: 11.2pt; margin: 13pt 0 5pt; page-break-after: avoid; }
p { margin: 0 0 7pt; } ul, ol { margin: 0 0 7pt; padding-left: 16pt; } li { margin: 0 0 3pt; }
table { border-collapse: collapse; width: 100%; margin: 4pt 0 9pt; font-size: 8pt; line-height: 1.3; page-break-inside: avoid; }
th, td { border: 1px solid #ddd; padding: 3pt 4pt; text-align: left; vertical-align: top; }
th { background: #f3f3f3; }
code { font-family: Menlo, monospace; font-size: 8.3pt; }
pre { background: #f6f6f6; border: 1px solid #e5e5e5; padding: 6pt 8pt; font-size: 7.8pt; white-space: pre-wrap; page-break-inside: avoid; }
pre code { font-size: 7.8pt; }
img { display: block; max-width: 100%; margin: 4pt auto 2pt; page-break-inside: avoid; }
p:has(img) { page-break-inside: avoid; }
em.cap { font-size: 8.5pt; }
"""


def main():
    md = (ROOT / "REPORT.md").read_text()
    body = markdown.markdown(md, extensions=["tables", "fenced_code"])
    html = f'<!doctype html><html><head><meta charset="utf-8"><base href="{ROOT.as_uri()}/"><style>{CSS}</style></head><body>{body}</body></html>'
    build = ROOT / "report-build"
    build.mkdir(exist_ok=True)
    page = build / "report.html"
    page.write_text(html)
    out = ROOT / "HW10-Utkarsh-Sharma.pdf"
    subprocess.run([CHROME, "--headless", "--disable-gpu", "--no-pdf-header-footer", "--allow-file-access-from-files",
                    f"--print-to-pdf={out}", page.as_uri()], check=True, capture_output=True)
    print("wrote", out)


if __name__ == "__main__":
    main()
