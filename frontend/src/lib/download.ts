/** The file name a `Content-Disposition` header suggests, or null when it
 * has none. Any folder part is dropped, the name is only ever a file name. */
export function dispositionFilename(header: string | null): string | null {
  if (!header) return null

  // RFC 6266: the encoded form wins over the plain one when both are sent.
  const encoded = header.match(/filename\*\s*=\s*UTF-8''([^;]+)/i)
  if (encoded) {
    try {
      const name = baseName(decodeURIComponent(encoded[1].trim()))
      if (name) return name
    } catch {
      // A broken encoding falls back to the plain form below.
    }
  }

  const plain = header.match(/filename\s*=\s*(?:"((?:[^"\\]|\\.)*)"|([^;]+))/i)
  if (!plain) return null
  return baseName(plain[1] !== undefined ? plain[1].replace(/\\(.)/g, '$1') : plain[2]) || null
}

function baseName(name: string) {
  return name.split(/[/\\]/).pop()!.trim()
}

/** Hands a blob to the browser as a file download. */
export function saveBlob(blob: Blob, filename: string) {
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = filename
  document.body.append(link)
  link.click()
  link.remove()
  // Some browsers start saving only after the click returns, so the URL is
  // released a little later, not right away.
  setTimeout(() => URL.revokeObjectURL(url), 10_000)
}
