"""从共享 proto 生成 Python gRPC 绑定。

用法：uv run python scripts/gen_pb.py
"""

from __future__ import annotations

import re
import shutil
import sys
import tempfile
from pathlib import Path

from grpc_tools import protoc

PROJECT_ROOT = Path(__file__).resolve().parents[1]
REPO_ROOT = PROJECT_ROOT.parent
PROTO_DIR = REPO_ROOT / "proto"
PROTO_FILE = PROTO_DIR / "maigo_plugin" / "v1" / "bridge.proto"
OUT_DIR = PROJECT_ROOT / "maigo_bridge" / "pb"

# grpc_python_out 生成的是绝对导入，改写为包内相对导入。
ABSOLUTE_IMPORT = re.compile(
    r"^(?:from maigo_plugin\.v1 import (bridge_pb2)|import (bridge_pb2)) as (\w+)$",
    re.MULTILINE,
)


def main() -> int:
    if not PROTO_FILE.is_file():
        print(f"找不到 proto：{PROTO_FILE}", file=sys.stderr)
        return 1
    OUT_DIR.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory() as staging:
        args = [
            "grpc_tools.protoc",
            f"-I{PROTO_DIR}",
            f"--python_out={staging}",
            f"--grpc_python_out={staging}",
            str(PROTO_FILE),
        ]
        code = protoc.main(args)
        if code != 0:
            print("protoc 生成失败", file=sys.stderr)
            return code
        generated = Path(staging) / "maigo_plugin" / "v1"
        for source in sorted(generated.glob("bridge_pb2*.py")):
            target = OUT_DIR / source.name
            text = source.read_text(encoding="utf-8")
            if source.name.endswith("_grpc.py"):
                text = ABSOLUTE_IMPORT.sub(r"from . import bridge_pb2 as \3", text)
            target.write_text(text, encoding="utf-8")
            print(f"写入 {target.relative_to(PROJECT_ROOT)}")
    init_file = OUT_DIR / "__init__.py"
    if not init_file.exists():
        init_file.write_text('"""Generated gRPC bindings for maigo.plugin.v1."""\n', encoding="utf-8")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
