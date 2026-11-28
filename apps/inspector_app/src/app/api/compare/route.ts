import { NextRequest, NextResponse } from 'next/server'

const MAX_FILE_BYTES = 16 * 1024 * 1024

export async function POST(request: NextRequest) {
  const apiUrl = process.env.INSPECTOR_API_URL
  if (!apiUrl) {
    return NextResponse.json({ error: 'INSPECTOR_API_URL is not configured' }, { status: 500 })
  }

  let formData: FormData
  try {
    formData = await request.formData()
  } catch {
    return NextResponse.json({ error: 'invalid form data' }, { status: 400 })
  }

  const beforeEntry = formData.get('before')
  const afterEntry = formData.get('after')
  if (!(beforeEntry instanceof File) || beforeEntry.size === 0) {
    return NextResponse.json({ error: "missing 'before' file" }, { status: 400 })
  }
  if (!(afterEntry instanceof File) || afterEntry.size === 0) {
    return NextResponse.json({ error: "missing 'after' file" }, { status: 400 })
  }
  if (beforeEntry.size > MAX_FILE_BYTES || afterEntry.size > MAX_FILE_BYTES) {
    return NextResponse.json({ error: 'image exceeds 16 MB limit' }, { status: 413 })
  }

  const roomName = (formData.get('room_name') as string) || 'Unknown Room'
  const floorUnit = (formData.get('floor_unit') as string) || ''

  const [beforeBuffer, afterBuffer] = await Promise.all([
    beforeEntry.arrayBuffer().then(Buffer.from),
    afterEntry.arrayBuffer().then(Buffer.from),
  ])

  const fd = new FormData()
  fd.append('room_name', roomName)
  if (floorUnit) fd.append('floor_unit', floorUnit)
  fd.append('before', new Blob([beforeBuffer], { type: beforeEntry.type || 'image/jpeg' }), beforeEntry.name)
  fd.append('after', new Blob([afterBuffer], { type: afterEntry.type || 'image/jpeg' }), afterEntry.name)

  try {
    const upstream = await fetch(`${apiUrl}/compare`, {
      method: 'POST',
      body: fd,
      cache: 'no-store',
    })

    const text = await upstream.text()
    let data: unknown
    try {
      data = JSON.parse(text)
    } catch {
      data = { error: text || `upstream returned ${upstream.status}` }
    }

    if (!upstream.ok) {
      return NextResponse.json(data, { status: upstream.status })
    }
    return NextResponse.json(data)
  } catch (err) {
    console.error('compare proxy error:', err)
    return NextResponse.json({ error: 'upstream request failed' }, { status: 502 })
  }
}
