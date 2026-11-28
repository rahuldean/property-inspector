const MAX_DIMENSION = 1600
const JPEG_QUALITY = 0.82
const SKIP_COMPRESSION_BYTES = 350 * 1024

/**
 * Resizes and compresses an image client-side before upload so vision models
 * receive a fast, appropriately sized JPEG instead of multi-megabyte raw photos.
 */
export async function compressImage(
  file: File,
  maxDim = MAX_DIMENSION,
  quality = JPEG_QUALITY,
): Promise<File> {
  if (typeof window === 'undefined' || !file.type.startsWith('image/')) {
    return file
  }

  let bitmap: ImageBitmap | null = null
  try {
    bitmap = await createImageBitmap(file)
    const { width, height } = bitmap

    if (file.size <= SKIP_COMPRESSION_BYTES && width <= maxDim && height <= maxDim) {
      return file
    }

    const scale = Math.min(1, maxDim / Math.max(width, height))
    const targetWidth = Math.max(1, Math.round(width * scale))
    const targetHeight = Math.max(1, Math.round(height * scale))

    const canvas = document.createElement('canvas')
    canvas.width = targetWidth
    canvas.height = targetHeight
    const ctx = canvas.getContext('2d')
    if (!ctx) return file

    ctx.drawImage(bitmap, 0, 0, targetWidth, targetHeight)

    const blob = await new Promise<Blob | null>((resolve) =>
      canvas.toBlob(resolve, 'image/jpeg', quality),
    )
    if (!blob || blob.size >= file.size) {
      return file
    }

    const baseName = file.name.replace(/\.[^.]+$/, '') || 'image'
    return new File([blob], `${baseName}.jpg`, {
      type: 'image/jpeg',
      lastModified: file.lastModified,
    })
  } catch {
    return file
  } finally {
    bitmap?.close()
  }
}
