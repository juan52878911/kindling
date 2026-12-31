// Package durable escribe ficheros de estado que tienen que sobrevivir a un corte.
package durable

import (
	"fmt"
	"os"
	"path/filepath"
)

// Escribir deja `datos` en `ruta` de forma que, tras un corte de luz, en disco
// quede el contenido VIEJO completo o el NUEVO completo, nunca una mezcla ni un
// fichero a medias.
//
// Son cuatro pasos y los cuatro hacen falta:
//
//  1. escribir a un temporal al lado — en el MISMO directorio, porque el rename
//     del paso 3 solo es atomico dentro del mismo sistema de ficheros;
//  2. llevar el TEMPORAL al disco antes del rename (Ordenar), o el rename
//     acabaria apuntando a un fichero cuyo contenido todavia vive en la cache
//     y se pierde con el corte;
//  3. rename, lo unico atomico que ofrece POSIX;
//  4. fsync del DIRECTORIO, o el propio rename puede no haber llegado al disco.
//
// En macOS el fsync(2) no vacía la caché del SSD; File.Sync de Go ya hace
// F_FULLFSYNC (internal/poll, desde Go 1.12), y cuesta ~5 ms en el M4 frente a
// 0,2 ms de un fsync. Por eso el paso 2 no es un Sync sino Ordenar (una
// barrera, ~0,7 ms): basta con que el contenido llegue al disco ANTES que el
// rename, y el F_FULLFSYNC del directorio del paso 4 asienta los dos. Una
// barrera completa por escritura, no dos.
//
// Saltarse el 4 es el error clasico, y el peor: al arrancar se lee el fichero
// VIEJO y se da por bueno. No hay error, no hay hueco, no hay nada que avise —
// simplemente el sistema recuerda algo que ya no es verdad.
//
// El temporal tiene nombre unico (CreateTemp): con uno fijo (ruta+".tmp"), dos
// escrituras concurrentes de la misma ruta se pisaban el temporal y el rename
// de una podia publicar los bytes de la otra a medias, o fallar porque la otra
// ya lo habia renombrado. CreateTemp lo crea 0600; los permisos se ponen con
// Chmod, asi que perm se aplica tal cual, sin pasar por la umask.
func Escribir(ruta string, datos []byte, perm os.FileMode) error {
	p, err := Preparar(ruta, datos, perm)
	if err != nil {
		return err
	}
	return p.Publicar()
}

// Preparado es un fichero que ya esta entero en disco, con un nombre temporal.
type Preparado struct{ tmp, ruta string }

// Preparar es la primera mitad de Escribir: todo menos el rename. Para adelantar
// el fsync del fichero mientras otra cosa, que tiene que llegar a disco ANTES de
// que exista ruta, todavia va de camino. Hay que acabar con Publicar o Descartar.
func Preparar(ruta string, datos []byte, perm os.FileMode) (*Preparado, error) {
	f, err := os.CreateTemp(filepath.Dir(ruta), filepath.Base(ruta)+".*.tmp")
	if err != nil {
		return nil, err
	}
	tmp := f.Name()
	// Cualquier fallo a partir de aqui borra el temporal: dejarlo tirado
	// convertiria un fallo de escritura en basura permanente al lado del bueno.
	if err := f.Chmod(perm); err != nil {
		f.Close()
		os.Remove(tmp)
		return nil, fmt.Errorf("chmod %s: %w", tmp, err)
	}
	if _, err := f.Write(datos); err != nil {
		f.Close()
		os.Remove(tmp)
		return nil, fmt.Errorf("writing %s: %w", tmp, err)
	}
	if err := Ordenar(f); err != nil {
		f.Close()
		os.Remove(tmp)
		return nil, fmt.Errorf("fsync %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return nil, err
	}
	return &Preparado{tmp, ruta}, nil
}

// Publicar le da su nombre y lleva el rename a disco.
func (p *Preparado) Publicar() error {
	if err := os.Rename(p.tmp, p.ruta); err != nil {
		os.Remove(p.tmp)
		return err
	}
	// El fsync del directorio no devuelve error a proposito: si el directorio no
	// se puede abrir, el rename YA ocurrio y el dato esta. Fallar aqui convertiria
	// un exito en un error, y el llamador reescribiria sin necesidad.
	if d, err := os.Open(filepath.Dir(p.ruta)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// Descartar borra el temporal.
func (p *Preparado) Descartar() { os.Remove(p.tmp) }

// Mover renombra `origen`, que YA está en disco (escrito con Escribir, o
// publicado con Renombrar), a `destino` y hace fsync del directorio: el
// rename llega al disco antes de volver. Es Renombrar sin el fsync del
// fichero, que ahí no lleva nada (P2). Mismo directorio, como Renombrar.
func Mover(origen, destino string) error {
	if err := os.Rename(origen, destino); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(destino))
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// Renombrar mueve `tmp` a `destino` de forma durable: el FICHERO al disco
// primero (Ordenar, por lo mismo que en Escribir: sin él el rename acaba
// apuntando a contenido que todavia vive en la cache), rename, y fsync del
// DIRECTORIO despues (o el rename mismo puede no haber llegado al disco).
//
// A diferencia de Escribir, aqui el contenido ya esta en disco de antemano
// —tipicamente un fichero grande construido por otro proceso (mkfs.ext4,
// dd)— y lo unico que falta es publicarlo de forma que EXISTIR EN destino
// IMPLIQUE ESTAR COMPLETO. `tmp` y `destino` deben estar en el MISMO
// directorio: el rename solo es atomico dentro del mismo sistema de ficheros.
func Renombrar(tmp, destino string) error {
	f, err := os.Open(tmp)
	if err != nil {
		return fmt.Errorf("opening %s to fsync before rename: %w", tmp, err)
	}
	if err := Ordenar(f); err != nil {
		f.Close()
		return fmt.Errorf("fsync %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, destino); err != nil {
		return err
	}
	// Ver el comentario equivalente en Escribir: el rename ya ocurrio, asi que
	// no fallar aqui no esconde nada.
	if d, err := os.Open(filepath.Dir(destino)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
