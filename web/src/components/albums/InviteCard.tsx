import { useEffect, useState } from 'react'
import { Button } from '@/components/ui/Modal'
import { type Album, joinAlbum, joinCount } from '@/lib/api'
import { showError } from '@/lib/dialog'
import { t } from '@/i18n'

// InviteCard 是别人的智能相册顶上的邀请：主人邀请我「自动加入我的照片」（album.invited）。
// 先说清楚有几张会被相册成员看到，加不加入由自己定；点了「不用了」就不再出现，以后还能在「…」里打开
export default function InviteCard({ album, onAnswered }: { album: Album; onAnswered: () => void }) {
  const [count, setCount] = useState<number | null>(null)
  const [saving, setSaving] = useState(false)
  useEffect(() => {
    let alive = true
    joinCount(album.id).then(
      (n) => alive && setCount(n),
      () => {},
    )
    return () => {
      alive = false
    }
  }, [album.id])

  const answer = async (on: boolean) => {
    setSaving(true)
    try {
      await joinAlbum(album.id, on)
      onAnswered()
    } catch (e) {
      showError(t('设置没有成功'), e)
    }
    setSaving(false)
  }
  return (
    <section className="mt-5 flex flex-wrap items-center gap-x-6 gap-y-3 rounded-panel bg-fg/[0.04] px-4 py-3.5">
      <div className="min-w-60 flex-1">
        <p className="text-body font-medium">{t('{name} 邀请你自动加入照片', { name: album.owner_name })}</p>
        <p className="mt-1 min-h-[1lh] text-caption leading-relaxed text-muted">
          {count !== null &&
            t('你有 {n} 张照片符合条件，相册成员都能看到。以后新的也会自动加入，随时可以关闭。', { n: count })}
        </p>
        <p className="mt-1 text-caption text-muted">{t('{name} 会看到你的选择。', { name: album.owner_name })}</p>
      </div>
      <div className="flex gap-2.5">
        <Button toolbar disabled={saving} onClick={() => void answer(false)}>
          {t('不用了')}
        </Button>
        <Button toolbar primary disabled={saving || count === null} onClick={() => void answer(true)}>
          {t('加入')}
        </Button>
      </div>
    </section>
  )
}
