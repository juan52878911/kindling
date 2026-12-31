// Package execflujo lee y escribe los eventos de salida del flujo NDJSON de un
// exec ({"stream":"stdout","data":"<base64>"}) sin pasar por encoding/json, que
// en un comando con mucha salida era casi todo el gasto del cliente y del
// daemon. Los bytes son los mismos; lo que no tenga exactamente esa forma se
// deja para encoding/json.
package execflujo

import (
	"bytes"
	"encoding/base64"
)

const (
	antes = `{"stream":"`
	medio = `","data":"`
	fin   = `"}`
)

// Leer reconoce un evento de salida en line y añade sus datos a dst. Con ok a
// false, line es otra cosa (o no es válida) y hay que decodificarla entera.
func Leer(dst, line []byte) (stream string, data []byte, ok bool) {
	resto, ok := bytes.CutPrefix(line, []byte(antes))
	if !ok {
		return "", nil, false
	}
	nombre, resto, ok := bytes.Cut(resto, []byte(medio))
	if !ok {
		return "", nil, false
	}
	switch string(nombre) {
	case "stdout":
		stream = "stdout"
	case "stderr":
		stream = "stderr"
	default:
		return "", nil, false
	}
	b64, ok := bytes.CutSuffix(resto, []byte(fin))
	// encoding/base64 se salta los saltos de línea, que en una cadena JSON no
	// valen.
	if !ok || bytes.IndexByte(b64, '\r') >= 0 || bytes.IndexByte(b64, '\n') >= 0 {
		return "", nil, false
	}
	data, err := base64.StdEncoding.AppendDecode(dst, b64)
	if err != nil {
		return "", nil, false
	}
	return stream, data, true
}

// Escribir añade a dst el evento de salida, con su salto de línea: lo mismo que
// daría un json.Encoder. stream es stdout o stderr.
func Escribir(dst []byte, stream string, data []byte) []byte {
	dst = append(append(append(dst, antes...), stream...), medio...)
	dst = base64.StdEncoding.AppendEncode(dst, data)
	return append(dst, fin+"\n"...)
}
