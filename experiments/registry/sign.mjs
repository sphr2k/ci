import { attestProvenance } from '@actions/attest'
import { createHash } from 'node:crypto'
import { readFileSync, writeFileSync } from 'node:fs'
import assert from 'node:assert/strict'

for (const name of process.argv.slice(2)) {
  const sha256 = createHash('sha256').update(readFileSync(name)).digest('hex')
  const result = await attestProvenance({
    subjects: [{ name, digest: { sha256 } }],
    token: '', skipWrite: true, sigstore: 'github'
  })
  assert.equal(result.attestationID, undefined)
  const material = result.bundle.verificationMaterial
  assert.equal(material.tlogEntries?.length ?? 0, 0)
  assert.equal(material.timestampVerificationData.rfc3161Timestamps.length, 1)
  writeFileSync(name + '.bundle.json', JSON.stringify(result.bundle))
  console.log(name, sha256, 'GitHub TSA')
}
