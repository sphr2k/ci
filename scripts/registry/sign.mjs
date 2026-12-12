import { attest, attestProvenance } from '@actions/attest'
import assert from 'node:assert/strict'
import { readFileSync, writeFileSync } from 'node:fs'
import { pathToFileURL } from 'node:url'

export const provenance = 'https://slsa.dev/provenance/v1'

export async function sign(name, digest, type, predicate, toolkit = { attest, attestProvenance }) {
  assert.match(digest, /^sha256:[a-f0-9]{64}$/)
  assert.ok(name && type)
  const options = {
    subjects: [{ name, digest: { sha256: digest.slice(7) } }],
    token: '', skipWrite: true, sigstore: 'github'
  }
  assert.equal(type === provenance, predicate === undefined)
  const result = type === provenance
    ? await toolkit.attestProvenance(options)
    : await toolkit.attest({ ...options, predicateType: type, predicate })
  assert.equal(result.attestationID, undefined)
  const material = result.bundle.verificationMaterial
  assert.equal(material.tlogEntries?.length ?? 0, 0)
  assert.equal(material.timestampVerificationData.rfc3161Timestamps.length, 1)
  return result.bundle
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const [name, digest, type, output, path] = process.argv.slice(2)
  const predicate = path ? JSON.parse(readFileSync(path, 'utf8')) : undefined
  writeFileSync(output, JSON.stringify(await sign(name, digest, type, predicate)), { flag: 'wx' })
}
