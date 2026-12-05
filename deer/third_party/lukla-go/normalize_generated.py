from pathlib import Path
for path in Path("pb").glob("*.pb.go"):
    lines = path.read_text().splitlines(keepends=True)
    path.write_text("".join(line for line in lines if not (line.startswith("//") and "protoc " in line and "protoc-gen-" not in line)))
