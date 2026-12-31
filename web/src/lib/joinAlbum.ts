import { type Album, joinAlbum, joinCount } from '@/lib/api'
import { askConfirm, showError } from '@/lib/dialog'
import { t } from '@/i18n'

// setJoin 打开、关掉「自动加入我的照片」：打开前先说清楚有几张会被相册成员看到，关掉前说照片会撤出来。改了返回 true
export async function setJoin(album: Album, on: boolean): Promise<boolean> {
  try {
    const n = on ? await joinCount(album.id) : 0
    const ok = on
      ? await askConfirm(t('自动加入我的照片？'), {
          message:
            album.join === 'paused'
              ? t('相册主人改了条件，你的照片已经先撤出。现在有 {n} 张符合条件，确认后相册成员都能看到。', { n })
              : t('你有 {n} 张照片符合条件，相册成员都能看到。以后新的也会自动加入，随时可以关闭。', { n }),
          confirmLabel: album.join === 'paused' ? t('继续加入') : t('开启'),
        })
      : await askConfirm(t('不再自动加入你的照片？'), {
          message: t('你的照片会从这个相册里撤出，图库里还在。'),
          confirmLabel: t('停止加入'),
        })
    if (!ok) return false
    await joinAlbum(album.id, on)
    return true
  } catch (e) {
    showError(t('设置没有成功'), e)
    return false
  }
}
