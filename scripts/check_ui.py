#!/usr/bin/env python3
"""无需前端依赖，校验单文件管理页的脚本语法与重复 ID。"""
import subprocess
from html.parser import HTMLParser
from pathlib import Path


class Page(HTMLParser):
    def __init__(self):
        super().__init__()
        self.ids = set()
        self.menu = {}
        self.panels = {}
        self.sections = []
        self.locations = {}
        self.in_script = False
        self.scripts = []

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        if "data-view" in attrs:
            view = attrs["data-view"]
            assert view not in self.menu, "重复菜单项: " + view
            self.menu[view] = attrs
        if tag == "section":
            if "data-view-panel" in attrs:
                view = attrs["data-view-panel"]
                assert view not in self.panels, "重复页面: " + view
                self.panels[view] = attrs
            self.sections.append(attrs.get("data-view-panel", self.sections[-1] if self.sections else None))
        if "id" in attrs:
            assert attrs["id"] not in self.ids, "页面存在重复 ID: " + attrs["id"]
            self.ids.add(attrs["id"])
            if self.sections:
                self.locations[attrs["id"]] = self.sections[-1]
        self.in_script = tag == "script"

    def handle_endtag(self, tag):
        if tag == "section":
            self.sections.pop()
        if tag == "script":
            self.in_script = False

    def handle_data(self, data):
        if self.in_script:
            self.scripts.append(data)


page = Page()
page.feed((Path(__file__).resolve().parent.parent / "web/index.html").read_text())
assert page.menu.keys() == page.panels.keys(), "菜单和页面不对应"
for view, button in page.menu.items():
    panel = page.panels[view]
    assert button["aria-controls"] == panel["id"] and panel["aria-labelledby"] == button["id"]
    assert (button.get("aria-current") == "page") == ("hidden" not in panel) == (view == "logs")
assert "status" not in page.menu
assert all(page.locations[key] == "logs" for key in ("status", "logs", "logSearch", "logLevel", "logDay", "exportLogs")), "状态和日志功能应位于同一页"
assert page.scripts, "页面脚本缺失"
for script in page.scripts:
    subprocess.run(["node", "--check", "--input-type=commonjs"], input=script, text=True, check=True)
print("管理页脚本、HTML ID、菜单与状态日志合并检查通过。")
