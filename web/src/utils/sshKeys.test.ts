import { describe, expect, it } from 'vitest'

import { defaultKeyName, parsePublicKeyLines } from './sshKeys'

describe('sshKeys', () => {
  it('parses one entry per key line and skips blanks and comments', () => {
    const rows = parsePublicKeyLines(`
      ssh-ed25519 AAAAMINI micke@MickeyMini
      # a note
      ssh-rsa AAAAPC micke@MickeyBeeHomePC
    `)
    expect(rows).toHaveLength(2)
    expect(rows[0]).toMatchObject({ type: 'ssh-ed25519', blob: 'AAAAMINI', comment: 'micke@MickeyMini', valid: true })
    expect(rows[1]).toMatchObject({ type: 'ssh-rsa', blob: 'AAAAPC', valid: true })
  })

  it('flags unknown key types and missing material as invalid', () => {
    const rows = parsePublicKeyLines('not-a-key AAAA\nssh-ed25519')
    expect(rows[0]?.valid).toBe(false)
    expect(rows[1]?.valid).toBe(false)
  })

  it('accepts ecdsa and security-key types', () => {
    expect(parsePublicKeyLines('ecdsa-sha2-nistp256 AAAAE2Vj mac')[0]?.valid).toBe(true)
    expect(parsePublicKeyLines('sk-ssh-ed25519@openssh.com AAAA sk')[0]?.valid).toBe(true)
  })

  it('derives the name from the comment, then from the blob', () => {
    const [withComment] = parsePublicKeyLines('ssh-ed25519 AAAA micke@MickeyMini')
    const [withoutComment] = parsePublicKeyLines('ssh-ed25519 AAAAabcdef')
    expect(defaultKeyName(withComment!, 0)).toBe('micke@MickeyMini')
    expect(defaultKeyName(withoutComment!, 0)).toBe('key-abcdef')
  })
})
