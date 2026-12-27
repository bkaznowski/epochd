#!/usr/bin/env bash
# Rebuilds the x86-64 code of the experiment with the local gcc, and the commands into bin/.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd); root=$(cd "$here/../.." && pwd)
tmp=$(mktemp -d); trap 'rm -r "$tmp"' EXIT

flags=(-c -std=gnu11 -O2 -Wall -fPIC -ffreestanding -fno-stack-protector -mno-red-zone
  -fcf-protection=none -fno-asynchronous-unwind-tables -fno-unwind-tables -U_FORTIFY_SOURCE -fno-ident)

# The vDSO hook, with a monotonic offset 32 bytes before its state.
cd "$root/pkg/trampoline/src"
gcc "${flags[@]}" -fno-plt -fomit-frame-pointer -o "$tmp/t.o" trampoline.c
ld -T link.ld -o ../trampoline_amd64.elf "$tmp/t.o"
objcopy -O binary ../trampoline_amd64.elf ../trampoline_amd64.bin
offset() { printf '%d' "0x$(nm ../trampoline_amd64.elf | awk -v n="$1" '$3==n{print $1}')"; }
sed -i -E "s/(GettimeofdayEntryOffset = ).*/\1$(offset gettimeofday_entry)/; s/(TimeEntryOffset         = ).*/\1$(offset time_entry)/; s/(	StateOffset = ).*/\1$(offset g_state)/" ../offsets_generated_amd64.go

# The routine that libc's waits are sent to.
cd "$root/pkg/inject/libc"
gcc "${flags[@]}" -mgeneral-regs-only -fno-tree-loop-distribute-patterns -o "$tmp/w.o" wait.c
ld --no-warn-rwx-segments -T l.ld -o "$tmp/w.elf" "$tmp/w.o"
objcopy -O binary "$tmp/w.elf" wait.bin

cd "$root"
mkdir -p "$here/bin"
go build -o "$here/bin/" "./experiments/monotonic/cmd/..."
gcc -D_GNU_SOURCE -o "$here/bin/cancel" "$here/tests/cancel.c" -lpthread
gcc -shared -fPIC -O2 -o "$here/bin/preload.so" "$here/preload.c"
echo "built into $here/bin"
