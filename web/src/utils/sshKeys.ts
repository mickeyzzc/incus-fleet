/** Parsing helpers for pasted SSH public keys. */

export interface ParsedPublicKey {
  /** The original line, trimmed. */
  line: string
  type: string
  blob: string
  comment: string
  valid: boolean
}

const KEY_TYPE = /^(ssh-(?:rsa|ed25519|dss)|ecdsa-sha2-nistp(?:256|384|521)|sk-[A-Za-z0-9@._-]+)$/

/** Splits pasted text into one entry per non-empty, non-comment line. */
export function parsePublicKeyLines(text: string): ParsedPublicKey[] {
  return text
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line.length > 0 && !line.startsWith('#'))
    .map((line) => {
      const [type = '', blob = '', ...rest] = line.split(/\s+/)
      return {
        line,
        type,
        blob,
        comment: rest.join(' '),
        valid: KEY_TYPE.test(type) && blob.length > 0,
      }
    })
}

/** Uses the key comment as the name, falling back to a short unique label. */
export function defaultKeyName(key: ParsedPublicKey, index: number): string {
  if (key.comment) {
    return key.comment
  }
  if (key.blob) {
    return `key-${key.blob.slice(-6)}`
  }
  return `key-${index + 1}`
}
