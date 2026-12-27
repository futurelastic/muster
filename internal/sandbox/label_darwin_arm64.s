#include "textflag.h"

// Jumps to the system library, for label_darwin.go.

// sandbox_check is variadic: on this architecture its fourth argument goes on the stack.
TEXT sandboxCheck<>(SB),NOSPLIT|NOFRAME,$0-0
	SUB	$32, RSP
	STP	(R29, R30), 16(RSP)
	MOVD	R3, 0(RSP)
	BL	libc_sandbox_check(SB)
	LDP	16(RSP), (R29, R30)
	ADD	$32, RSP
	RET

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
