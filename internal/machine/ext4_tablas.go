package machine

import (
	"encoding/binary"
	"fmt"
	"os"
)

// Discos ext4 que formatea el daemon (overlay, volúmenes, carpetas compartidas).
//
// mke2fs con -E nodiscard deja las tablas de inodos sin inicializar y el
// kernel del invitado las llena de ceros en segundo plano (ext4lazyinit) al
// montar: 8 MiB por overlay de 512 MiB y 16 por volumen de 1 GiB que el
// invitado escribe sin haber guardado nada. Y el journal de un volumen
// (32 MiB) lo pone a cero mke2fs con FALLOC_FL_ZERO_RANGE: extensiones
// reservadas que cuentan como disco aunque se lean como ceros.
//
// Con -E discard, en un fichero mke2fs perfora (PUNCH_HOLE) en vez de
// escribir, sabe que lo perforado se lee como ceros y marca las tablas como
// ITABLE_ZEROED sin tocarlas. lazy_journal_init=1 deja el journal sin
// escribir por la misma razón. Las dos cosas solo valen porque el fichero
// acaba de nacer con Truncate: todo es hueco y se lee como ceros aunque la
// perforación no esté soportada (en macOS, por ejemplo, mke2fs no puede
// perforar, no marca nada y todo queda como antes).
const (
	opcionesMkfsNuevo        = "discard"
	opcionesMkfsNuevoJournal = "discard,lazy_journal_init=1"
)

// Campos del superbloque y de los descriptores de grupo de ext4 que mira
// tablasSinCerar (offsets de la documentación del formato en disco).
const (
	ext4SuperOff        = 1024
	ext4Magic           = 0xEF53
	ext4RoCompatGdtCsum = 0x10
	ext4RoCompatMetaCs  = 0x400
	ext4Incompat64bit   = 0x80
	ext4BgInodeZeroed   = 0x4
)

// tablasSinCerar dice si el ext4 de path tiene algún grupo con la tabla de
// inodos sin inicializar: un disco formateado así hace que el invitado la
// escriba entera al montarlo. Sin gdt_csum ni metadata_csum el kernel no
// inicializa nada en diferido (los ext4 de internal/ext4), así que la
// respuesta es no.
func tablasSinCerar(path string) (bool, error) {
	f, err := abrirPropio(path, os.O_RDONLY)
	if err != nil {
		return false, err
	}
	defer f.Close()
	sb := make([]byte, 1024)
	if _, err := f.ReadAt(sb, ext4SuperOff); err != nil {
		return false, err
	}
	le := binary.LittleEndian
	if le.Uint16(sb[0x38:]) != ext4Magic {
		return false, fmt.Errorf("%s: not an ext4 filesystem", path)
	}
	if le.Uint32(sb[0x64:])&(ext4RoCompatGdtCsum|ext4RoCompatMetaCs) == 0 {
		return false, nil
	}
	logBloque := le.Uint32(sb[0x18:])
	if logBloque > 6 {
		return false, fmt.Errorf("%s: block size 1024<<%d out of range", path, logBloque)
	}
	bloque := int64(1024) << logBloque
	bloques := uint64(le.Uint32(sb[0x04:]))
	tamDesc := int64(32)
	if le.Uint32(sb[0x60:])&ext4Incompat64bit != 0 {
		bloques |= uint64(le.Uint32(sb[0x150:])) << 32
		tamDesc = int64(le.Uint16(sb[0xFE:]))
	}
	primero := uint64(le.Uint32(sb[0x14:]))
	porGrupo := uint64(le.Uint32(sb[0x20:]))
	if porGrupo == 0 || bloques <= primero || tamDesc < 32 {
		return false, fmt.Errorf("%s: inconsistent superblock", path)
	}
	grupos := (bloques - primero + porGrupo - 1) / porGrupo
	// Un disco del daemon tiene unas decenas de grupos; el tope evita leer
	// medio fichero si el superbloque miente.
	if grupos > 1<<16 {
		return false, fmt.Errorf("%s: %d block groups", path, grupos)
	}
	gdt := make([]byte, int64(grupos)*tamDesc)
	if _, err := f.ReadAt(gdt, int64(primero+1)*bloque); err != nil {
		return false, err
	}
	for g := int64(0); g < int64(grupos); g++ {
		if le.Uint16(gdt[g*tamDesc+0x12:])&ext4BgInodeZeroed == 0 {
			return true, nil
		}
	}
	return false, nil
}
