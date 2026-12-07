#!/usr/bin/env python3
"""Set scalar values in a YAML config by dotted path, keeping the rest of the file as is.

Usage: config-set.py <in> <out> <dotted.path>=<value>...

Only block mappings are walked; a missing key is added at the end of its parent
block. <value> is written verbatim as a YAML scalar. The result must parse to the
input plus exactly the requested values, otherwise nothing is written. Used by
upgrade.sh --set; never prints values from the file.
"""
import sys

import yaml


def die(msg):
    print(f"config-set: {msg}", file=sys.stderr)
    sys.exit(1)


def indent_of(line):
    return len(line) - len(line.lstrip(" "))


def significant(line):
    stripped = line.strip()
    return stripped != "" and not stripped.startswith("#")


def find_key(lines, start, end, indent, key):
    """Index of `key:` at exactly `indent` within [start, end), or None."""
    for i in range(start, end):
        line = lines[i]
        if not significant(line) or indent_of(line) != indent:
            continue
        body = line.strip()
        if body.startswith("- "):
            die(f"'{key}' sits in a list, which is not supported")
        name = body.split(":", 1)[0].strip().strip("'\"")
        if name == key and ":" in body:
            return i
    return None


def block_end(lines, key_line, end):
    """End (exclusive) of the block owned by the key on key_line."""
    parent = indent_of(lines[key_line])
    last = key_line
    for i in range(key_line + 1, end):
        if significant(lines[i]):
            if indent_of(lines[i]) <= parent:
                break
            last = i
    return last + 1


def set_path(lines, path, value):
    start, end, indent, step = 0, len(lines), 0, 2
    for depth, key in enumerate(path):
        i = find_key(lines, start, end, indent, key)
        last = depth == len(path) - 1
        if i is None:
            new = []
            for d, k in enumerate(path[depth:]):
                pad = " " * (indent + d * step)
                new.append(f"{pad}{k}: {value}\n" if depth + d == len(path) - 1 else f"{pad}{k}:\n")
            at = end
            while at > start and not significant(lines[at - 1]):
                at -= 1
            if at > 0 and not lines[at - 1].endswith("\n"):
                lines[at - 1] += "\n"
            lines[at:at] = new
            return
        body = lines[i].split(":", 1)[1].strip()
        if last:
            if body == "" or "#" in body or body[0] in "|>{[&*!":
                die(f"'{'.'.join(path)}' is not a plain inline scalar")
            lines[i] = f"{' ' * indent}{lines[i].strip().split(':', 1)[0]}: {value}\n"
            return
        if body != "":
            die(f"'{'.'.join(path[: depth + 1])}' is not a mapping")
        child_end = block_end(lines, i, end)
        children = [j for j in range(i + 1, child_end) if significant(lines[j])]
        child_indent = indent_of(lines[children[0]]) if children else indent + step
        if children:
            step = child_indent - indent
        start, end, indent = i + 1, child_end, child_indent


def expected(data, path, value):
    node = data
    for key in path[:-1]:
        if node.get(key) is None:
            node[key] = {}
        node = node[key]
        if not isinstance(node, dict):
            die(f"'{key}' is not a mapping")
    node[path[-1]] = yaml.safe_load(value)


def main():
    if len(sys.argv) < 4:
        die("usage: config-set.py <in> <out> <dotted.path>=<value>...")
    src, dst, assignments = sys.argv[1], sys.argv[2], sys.argv[3:]
    with open(src, encoding="utf-8") as f:
        text = f.read()
    data = yaml.safe_load(text)
    if not isinstance(data, dict):
        die(f"{src} is not a YAML mapping")
    lines = text.splitlines(keepends=True)
    for assignment in assignments:
        path_text, sep, value = assignment.partition("=")
        path = [p for p in path_text.strip().split(".") if p]
        value = value.strip()
        if not sep or not path or not value or "\n" in value:
            die(f"bad assignment '{assignment}'; use dotted.path=value")
        set_path(lines, path, value)
        expected(data, path, value)
    result = "".join(lines)
    if yaml.safe_load(result) != data:
        die("the edited file does not parse to the requested change; nothing written")
    with open(dst, "w", encoding="utf-8") as f:
        f.write(result)


if __name__ == "__main__":
    main()
