import { useEffect, useState } from 'react'
import Checkbox from '@/components/ui/Checkbox'
import { type Album, listUsers, type User } from '@/lib/api'
import { t } from '@/i18n'

// InviteOption 是「邀请成员自动加入照片」，新建智能相册和「权限设置」里都用，只有共享的、自动同步的智能相册有。
// 已经在邀请的相册（album）下面写着谁加入了、谁拒绝了、谁还没回答
export default function InviteOption({
  album,
  members,
  checked,
  onChange,
  className,
}: {
  album?: Album
  members: string[] // 分享给谁，空的是所有人
  checked: boolean
  onChange: (on: boolean) => void
  className?: string
}) {
  const [users, setUsers] = useState<User[]>([])
  const known = !!album && (album.invite || !!Object.keys(album.answers ?? {}).length)
  useEffect(() => {
    if (!known) return
    let alive = true
    listUsers().then(
      (list) => alive && setUsers(list),
      () => {},
    )
    return () => {
      alive = false
    }
  }, [known])
  const shared = users.filter((u) => u.id !== album?.owner && (members.length ? members.includes(u.id) : !u.away))
  const said = (answer?: string) =>
    shared
      .filter((u) => album?.answers?.[u.id] === answer)
      .map((u) => u.name)
      .join(', ')
  const waiting = album?.invite && checked ? said() : ''
  const lines = [
    said('joined') && t('已加入：{names}', { names: said('joined') }),
    waiting && t('已邀请：{names}', { names: waiting }),
    said('paused') && t('待确认新条件：{names}', { names: said('paused') }),
    said('declined') && t('已拒绝：{names}', { names: said('declined') }),
    said('stopped') && t('已停止：{names}', { names: said('stopped') }),
    said('left') && t('已移除相册：{names}', { names: said('left') }),
  ].filter(Boolean)
  return (
    <div className={className}>
      <Checkbox checked={checked} onChange={onChange} title={t('邀请成员自动加入照片')}>
        {t('对方打开相册时会看到邀请，加不加入由对方决定。')}
      </Checkbox>
      {lines.length > 0 && <p className="mt-2 pl-7 text-caption text-muted">{lines.join(' · ')}</p>}
    </div>
  )
}
