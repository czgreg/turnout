import { useState } from 'react';
import { Alert, Button, Card, Form, Input, Space, Tag, Typography } from '@arco-design/web-react';
import { IconLock, IconUser } from '@arco-design/web-react/icon';
import * as api from '../api';
import type { AuthMe } from '../types';

/* 账号安全 — the only place the console writes admin credentials.
 *
 * The server stores a PBKDF2 record in /var/lib/turnout/credentials.json;
 * this page never sees the hash and the form never receives the current
 * password back. Three things drive the form:
 *
 * 1. current_password is required even though the request carries a valid
 *    session — it is the re-authentication step for a destructive change,
 *    and the server returns 401 invalid_credentials (here: "当前密码不对")
 *    when it is wrong.
 * 2. A successful change kills every other session. The response sets a
 *    fresh cookie for this tab, so this page stays logged in — but a second
 *    browser (or healthwatch/scripts still using turnout/turnout) is cut off
 *    until it logs in with the new password.
 * 3. Scripts authenticate with the same username/password. Changing them
 *    here breaks any script still passing the old ones, which is why the
 *    success message says so instead of just "saved".
 */

interface Props {
  me: AuthMe | null;
  onChanged: (next: AuthMe) => void;
}

export default function AccountPage({ me, onChanged }: Props) {
  const [form] = Form.useForm();
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState('');
  const [ok, setOk] = useState('');

  const submit = async (values: {
    current_password: string;
    username: string;
    new_password: string;
    confirm: string;
  }) => {
    setErr('');
    setOk('');
    if ((values.new_password || '') !== (values.confirm || '')) {
      setErr('两次输入的新密码不一致');
      return;
    }
    setBusy(true);
    try {
      const next = await api.changeCredentials(
        values.current_password || '',
        (values.username || '').trim(),
        values.new_password || '',
      );
      form.setFieldsValue({ current_password: '', new_password: '', confirm: '' });
      onChanged(next);
      setOk(
        `已更新，当前登录用户为 ${next.username}。其它已登录的浏览器需要重新登录，` +
          'healthwatch 和脚本也要同步改成新账号密码。',
      );
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Space direction="vertical" size={16} style={{ width: '100%', maxWidth: 640 }}>
      <Card className="summary-card">
        <Space size={12}>
          <IconUser />
          <span>
            当前用户：<b>{me?.username || '—'}</b>
          </span>
          {me?.default_credentials ? (
            <Tag color="orange">默认密码未修改</Tag>
          ) : (
            <Tag color="green">已使用自定义密码</Tag>
          )}
        </Space>
      </Card>

      <Card title="修改用户名和密码" className="summary-card">
        <Typography.Paragraph type="secondary">
          首次部署的账号是 <code>turnout / turnout</code>。用户名 3–32 位，可用字母、数字和{' '}
          <code>_ . -</code>；密码至少 8 位。凭据保存在节点的
          <code>/var/lib/turnout/credentials.json</code>（0600，PBKDF2 哈希），
          重启后仍然有效；改完会注销所有其它会话。
        </Typography.Paragraph>
        <Form
          form={form}
          layout="vertical"
          onSubmit={submit}
          initialValues={{ username: me?.username || '', current_password: '', new_password: '', confirm: '' }}
          autoComplete="off"
        >
          <Form.Item label="当前密码" field="current_password" rules={[{ required: true, message: '必填' }]}>
            <Input.Password prefix={<IconLock />} placeholder="用于确认是你本人操作" autoComplete="current-password" />
          </Form.Item>
          <Form.Item
            label="新用户名"
            field="username"
            rules={[
              { required: true, message: '必填' },
              { match: /^[A-Za-z0-9_.-]{3,32}$/, message: '3–32 位，仅字母数字和 _ . -' },
            ]}
          >
            <Input prefix={<IconUser />} placeholder="turnout" spellCheck={false} autoComplete="username" />
          </Form.Item>
          <Form.Item
            label="新密码"
            field="new_password"
            rules={[
              { required: true, message: '必填' },
              { minLength: 8, message: '至少 8 位' },
            ]}
          >
            <Input.Password prefix={<IconLock />} placeholder="至少 8 位" autoComplete="new-password" />
          </Form.Item>
          <Form.Item
            label="确认新密码"
            field="confirm"
            rules={[
              { required: true, message: '必填' },
              { minLength: 8, message: '至少 8 位' },
            ]}
          >
            <Input.Password prefix={<IconLock />} placeholder="再输一次" autoComplete="new-password" />
          </Form.Item>
          {err && <Alert type="error" content={err} style={{ marginBottom: 12 }} />}
          {ok && <Alert type="success" content={ok} style={{ marginBottom: 12 }} />}
          <Button type="primary" htmlType="submit" loading={busy}>
            保存
          </Button>
        </Form>
      </Card>
    </Space>
  );
}
