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

  const imageEntry = formData.get('image')
  if (!(imageEntry instanceof File) || imageEntry.size === 0) {
    return NextResponse.json({ error: "missing 'image' file" }, { status: 400 })
  }
  if (imageEntry.size > MAX_FILE_BYTES) {
    return NextResponse.json({ error: 'image exceeds 16 MB limit' }, { status: 413 })
  }

  const roomName = (formData.get('room_name') as string) || 'Unknown Room'
  const floorUnit = (formData.get('floor_unit') as string) || ''

  const imageBuffer = Buffer.from(await imageEntry.arrayBuffer())

  const fd = new FormData()
  fd.append('room_name', roomName)
  if (floorUnit) fd.append('floor_unit', floorUnit)
  fd.append('image', new Blob([imageBuffer], { type: imageEntry.type || 'image/jpeg' }), imageEntry.name)

  try {
    const upstream = await fetch(`${apiUrl}/analyze`, {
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
    console.error('analyze proxy error:', err)
    return NextResponse.json({ error: 'upstream request failed' }, { status: 502 })
  }
}
