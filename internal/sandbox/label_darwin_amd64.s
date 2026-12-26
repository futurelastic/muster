#include "textflag.h"

// Jumps to the system library, for label_darwin.go.

// sandbox_check is variadic: AL is how many vector registers its arguments use.
TEXT sandboxCheck<>(SB),NOSPLIT,$0-0
	XORL	AX, AX
	JMP	libc_sandbox_check(SB)

TEXT procListPids<>(SB),NOSPLIT,$0-0
	JMP	libc_proc_listpids(SB)

TEXT sysctl<>(SB),NOSPLIT,$0-0
	JMP	libc_sysctl(SB)

GLOBL	·sandboxCheckAddr(SB), RODATA, $8
DATA	·sandboxCheckAddr(SB)/8, $sandboxCheck<>(SB)
GLOBL	·procListPidsAddr(SB), RODATA, $8
DATA	·procListPidsAddr(SB)/8, $procListPids<>(SB)
GLOBL	·sysctlAddr(SB), RODATA, $8
DATA	·sysctlAddr(SB)/8, $sysctl<>(SB)
