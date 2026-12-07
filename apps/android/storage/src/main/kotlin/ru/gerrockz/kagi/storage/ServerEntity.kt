package ru.gerrockz.kagi.storage

import androidx.room.Entity
import androidx.room.ForeignKey
import androidx.room.Index
import androidx.room.PrimaryKey
import ru.gerrockz.kagi.parser.ServerKind

@Entity(
    tableName = "servers",
    foreignKeys = [
        ForeignKey(
            entity = SubscriptionEntity::class,
            parentColumns = ["id"],
            childColumns = ["subscriptionId"],
            // Удаление подписки удаляет её серверы; ручные серверы — subscriptionId = null
            onDelete = ForeignKey.CASCADE,
        ),
    ],
    indices = [Index("subscriptionId")],
)
data class ServerEntity(
    @PrimaryKey(autoGenerate = true) val id: Long = 0,
    /** null — ручной сервер (секция «Вручную»). */
    val subscriptionId: Long?,
    val name: String,
    val description: String?,
    val kind: ServerKind,
    val configJson: String,
    val sortIndex: Int = 0,
)
