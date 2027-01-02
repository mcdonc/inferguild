// Package memberapi holds the wire shapes of the hall's member
// REST surface: the types the guildhall's handlers encode and the
// guild CLI decodes. One definition per shape is the point. A
// renamed field is one edit here, visible in review, instead of
// two silent ones on either side.
//
// The JSON tags are the contract. Shipped binaries read the tags
// this package carries, so a tag rename is a wire break for old
// clients even when both sides edit together. Add fields freely.
// Retire one by emptying it and keeping the tag, the way the
// signed catalog retires a field (PROTOCOL.md §4): the wire
// domain does not move, and an old client keeps verifying.
//
// The package covers the member and founder routes of
// docs/rest-api.md, plus the public and machine routes the CLI
// reads: the invite attestation, the redemption mint, the catalog
// read, and the node route's account status. The daemon's own
// wire lives in protocol/; this surface is the member's.
package memberapi
