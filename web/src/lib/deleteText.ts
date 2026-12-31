import { t } from '@/i18n'
import type { Asset } from './api'

// 删除确认里的话：DeleteConfirm 那张卡片，和内嵌进 YesNAS 时它的确认框，说的一样。
// me 是我：别人分享的照片只从我这里删掉，要说清楚不影响别人。
// total 是一共几张：全部删除时还有没加载的，按这个数说；permanent 是「最近删除」里的永久删除
export function deleteText(assets: Asset[], me: string, total?: number, permanent?: boolean) {
  const photos = assets.filter((a) => a.type !== 'video').length
  const videos = assets.length - photos
  const theirs = assets.filter((a) => a.uploaded_by !== me).length
  const onlyTheirs = theirs > 0 && theirs === assets.length && (total === undefined || total === theirs)
  // 只有照片或只有视频时写清是哪种，混在一起就只说几项，标题短一点
  const what =
    total !== undefined
      ? t('全部 {v0} 项', { v0: total.toLocaleString() })
      : videos === 0
        ? t('{photos} 张照片', { photos })
        : photos === 0
          ? t('{videos} 个视频', { videos })
          : t('{length} 项', { length: assets.length })
  return {
    title: permanent ? t('永久删除 {what}？', { what }) : t('删除 {what}？', { what }),
    message: permanent
      ? onlyTheirs
        ? t('你将不再看到这些内容，原文件和其他人不受影响')
        : theirs > 0
          ? t('自己上传的，原始文件也会从磁盘上删除，无法恢复；别人分享的，原文件和其他人不受影响')
          : t('原始文件也会从磁盘上删除，无法恢复')
      : onlyTheirs
        ? t('只从你的相册里移除，不影响其他人')
        : theirs > 0
          ? t('别人分享的只从你的相册里移除，不影响其他人')
          : t('可在最近删除中恢复'),
    confirm: permanent ? t('永久删除') : t('删除'),
    theirs,
  }
}
