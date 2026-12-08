//go:build ignore

// gofuncaddr prints the file offset of a function in a Go binary (what a
// uprobe attaches to),
// even when the binary is stripped, PIE, or externally linked. It finds the
// pclntab, then the runtime moduledata that points at it (directly, or via a
// R_X86_64_RELATIVE relocation in PIE binaries) to recover runtime.text.
//
// Usage: go run fork/capture/gofuncaddr.go <binary> <func>
package main

import (
	"bytes"
	"debug/elf"
	"debug/gosym"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
)

var pclnMagic = []byte{0xf1, 0xff, 0xff, 0xff, 0, 0, 1, 8} // Go 1.20+

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: gofuncaddr <binary> <func>")
		os.Exit(2)
	}
	addr, addrToOff, err := run(os.Args[1], os.Args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	off, ok := addrToOff(addr)
	if !ok {
		fmt.Fprintln(os.Stderr, "address not in a LOAD segment")
		os.Exit(1)
	}
	fmt.Printf("0x%x\n", off)
}

func run(path, name string) (uint64, func(uint64) (uint64, bool), error) {
	f, err := elf.Open(path)
	if err != nil {
		return 0, nil, err
	}
	defer f.Close()
	toOff := func(addr uint64) (uint64, bool) {
		for _, p := range f.Progs {
			if p.Type == elf.PT_LOAD && addr >= p.Vaddr && addr < p.Vaddr+p.Filesz {
				return addr - p.Vaddr + p.Off, true
			}
		}
		return 0, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, nil, err
	}
	pclnOff := bytes.Index(raw, pclnMagic)
	if pclnOff < 0 {
		return 0, nil, errors.New("pclntab not found")
	}
	pclnAddr, ok := offToAddr(f, uint64(pclnOff))
	if !ok {
		return 0, nil, errors.New("pclntab not in a LOAD segment")
	}
	text, err := runtimeText(f, raw, pclnAddr)
	if err != nil {
		return 0, nil, err
	}
	table, err := gosym.NewTable(nil, gosym.NewLineTable(raw[pclnOff:], text))
	if err != nil {
		return 0, nil, err
	}
	fn := table.LookupFunc(name)
	if fn == nil {
		return 0, nil, fmt.Errorf("%s not found", name)
	}
	return fn.Entry, toOff, nil
}

// moduledata word index of the text field: pcHeader, six slices, findfunctab,
// minpc, maxpc, text.
const textWord = 1 + 6*3 + 1 + 2

func runtimeText(f *elf.File, raw []byte, pclnAddr uint64) (uint64, error) {
	le := binary.LittleEndian
	var ptr [8]byte
	le.PutUint64(ptr[:], pclnAddr)
	// Non-PIE: moduledata holds absolute pointers in the file.
	for off := 0; f.Type == elf.ET_EXEC; off++ {
		i := bytes.Index(raw[off:], ptr[:])
		if i < 0 {
			break
		}
		off += i
		if t := off + textWord*8; t+8 <= len(raw) {
			if v := le.Uint64(raw[t:]); v != 0 && inExec(f, v) {
				return v, nil
			}
		}
	}
	// PIE: pointers live in RELATIVE relocation addends.
	rela := f.Section(".rela.dyn")
	if rela == nil {
		return 0, errors.New("runtime.text not found")
	}
	data, err := rela.Data()
	if err != nil {
		return 0, err
	}
	addends := map[uint64]uint64{}
	var mdAddr uint64
	for i := 0; i+24 <= len(data); i += 24 {
		off, info, add := le.Uint64(data[i:]), le.Uint64(data[i+8:]), le.Uint64(data[i+16:])
		if uint32(info) != uint32(elf.R_X86_64_RELATIVE) {
			continue
		}
		addends[off] = add
		if add == pclnAddr {
			mdAddr = off
		}
	}
	if mdAddr == 0 {
		return 0, errors.New("moduledata relocation not found")
	}
	if v, ok := addends[mdAddr+textWord*8]; ok && inExec(f, v) {
		return v, nil
	}
	return 0, errors.New("runtime.text relocation not found")
}

func offToAddr(f *elf.File, off uint64) (uint64, bool) {
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD && off >= p.Off && off < p.Off+p.Filesz {
			return off - p.Off + p.Vaddr, true
		}
	}
	return 0, false
}

func inExec(f *elf.File, addr uint64) bool {
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD && p.Flags&elf.PF_X != 0 && addr >= p.Vaddr && addr < p.Vaddr+p.Memsz {
			return true
		}
	}
	return false
}
