/**
 * Reads a Blob/File slice into bytes without ever loading the whole File at
 * once. Prefers the modern Blob.arrayBuffer() API and falls back to
 * FileReader for browsers/environments that lack it.
 */
export async function readBlobBytes(blob: Blob): Promise<Uint8Array> {
  if (blob !== null && typeof blob === 'object') {
    const arrayBuffer = (blob as Blob).arrayBuffer
    if (typeof arrayBuffer === 'function') {
      const buffer = await arrayBuffer.call(blob)
      return new Uint8Array(buffer)
    }
  }

  const Reader = (globalThis as { FileReader?: typeof FileReader }).FileReader
  if (typeof Reader !== 'function') {
    throw new Error('当前环境不支持读取文件块')
  }
  return new Promise<Uint8Array>((resolve, reject) => {
    const reader = new Reader()
    reader.onload = (): void => {
      const result = reader.result
      if (result instanceof ArrayBuffer) {
        resolve(new Uint8Array(result))
        return
      }
      reject(new Error('读取文件块失败：结果不是二进制数据'))
    }
    reader.onerror = (): void => {
      reject(reader.error ?? new Error('读取文件块失败'))
    }
    reader.readAsArrayBuffer(blob)
  })
}
